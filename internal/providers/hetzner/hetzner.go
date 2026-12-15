// Package hetzner is the Hetzner DNS provider. It talks directly to the current
// Hetzner Cloud API (https://api.hetzner.cloud/v1, zones and RRSets); the retired
// dns.hetzner.com API is not used. Zones are addressed by name and must be in
// primary mode.
package hetzner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
)

// KeyAPIToken is the key of the credentials Secret that holds the Hetzner Cloud
// API token (a project token with read and write access).
const KeyAPIToken = "apiToken"

const (
	defaultBaseURL = "https://api.hetzner.cloud/v1"
	pageSize       = 50
	maxPages       = 200
	maxRespBytes   = 8 << 20
	minTTL         = 60
	maxTXTChunk    = 255
	maxRetryAfter  = 3600
	maxPolls       = 20
	pollInterval   = time.Second
	apexName       = "@"
	actionRunning  = "running"
	actionError    = "error"
)

// Client is a providers.Provider for one zone of the Hetzner Cloud DNS API.
type Client struct {
	origin string
	token  string

	// baseURL and httpClient are unexported so tests in this package can point
	// the Client at an httptest server.
	baseURL      string
	httpClient   *http.Client
	pollInterval time.Duration
	now          func() time.Time
}

var _ providers.Provider = (*Client)(nil)

// New builds the Client for the zone origin (FQDN) from the credentials Secret
// data. Errors name the missing key, never its value.
func New(origin string, creds map[string][]byte) (*Client, error) {
	origin = dnsname.Canonical(origin)
	if origin == "" {
		return nil, errors.New("hetzner: zone origin is empty")
	}
	var missing []string
	token := strings.TrimSpace(string(creds[KeyAPIToken]))
	if token == "" {
		missing = append(missing, KeyAPIToken)
	}
	if len(missing) > 0 {
		return nil, providers.CredentialsError("credentials secret has missing or invalid keys: " + strings.Join(missing, ", "))
	}
	return &Client{
		origin:       origin,
		token:        token,
		baseURL:      defaultBaseURL,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		pollInterval: pollInterval,
		now:          time.Now,
	}, nil
}

// Origin implements providers.Provider.
func (c *Client) Origin() string { return c.origin }

type apiRecord struct {
	Value   string `json:"value"`
	Comment string `json:"comment,omitempty"`
}

type apiRRSet struct {
	Name    string      `json:"name"`
	Type    string      `json:"type"`
	TTL     *int        `json:"ttl,omitempty"`
	Records []apiRecord `json:"records"`
}

type listResponse struct {
	RRSets []apiRRSet `json:"rrsets"`
	Meta   struct {
		Pagination struct {
			NextPage *int `json:"next_page"`
		} `json:"pagination"`
	} `json:"meta"`
}

type apiAction struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type actionResponse struct {
	Action *apiAction `json:"action"`
}

// GetRecords implements providers.Provider: it lists every RRSet of the zone.
func (c *Client) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	var out []managerapi.Record
	page := 1
	for i := 0; i < maxPages; i++ {
		q := url.Values{}
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(pageSize))
		var resp listResponse
		if err := c.do(ctx, http.MethodGet, c.zonePath("rrsets")+"?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, set := range resp.RRSets {
			rec := managerapi.Record{
				Name: c.absoluteName(set.Name),
				Type: strings.ToUpper(set.Type),
			}
			if set.TTL != nil {
				rec.TTL = *set.TTL
			}
			for _, r := range set.Records {
				v := r.Value
				if rec.Type == "TXT" {
					v = unquoteTXT(v)
				}
				rec.Values = append(rec.Values, v)
			}
			out = append(out, rec)
		}
		next := resp.Meta.Pagination.NextPage
		if next == nil || *next <= page {
			return out, nil
		}
		page = *next
	}
	return nil, &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the zone has too many record sets to list"}
}

// PutRecords implements providers.Provider: each named set is created, or its
// values and TTL replaced when it exists.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	for _, r := range records {
		if len(r.Values) == 0 {
			return fmt.Errorf("hetzner: record %s %s has no values", r.Name, r.Type)
		}
	}
	// Sets are written in reverse order. The caller lists each record before its
	// ownership marker; writing the marker first means a record is never in place
	// without its marker if a later call fails.
	for i := len(records) - 1; i >= 0; i-- {
		if err := c.putSet(ctx, records[i]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) putSet(ctx context.Context, r managerapi.Record) error {
	typ := strings.ToUpper(r.Type)
	name, err := c.relativeName(r.Name)
	if err != nil {
		return err
	}
	values := encodeValues(typ, r.Values)
	ttl := clampTTL(r.TTL)

	body := apiRRSet{Name: name, Type: typ, Records: values}
	if ttl > 0 {
		body.TTL = &ttl
	}
	var created actionResponse
	err = c.do(ctx, http.MethodPost, c.zonePath("rrsets"), body, &created)
	if err == nil {
		return c.waitAction(ctx, created.Action)
	}
	var he *httpError
	if !errors.As(err, &he) || he.apiCode != "uniqueness_error" {
		return err
	}

	// The set exists: replace its records, then its TTL.
	setPath := c.zonePath("rrsets", name, typ, "actions")
	var set actionResponse
	if err := c.do(ctx, http.MethodPost, setPath+"/set_records", map[string]any{"records": values}, &set); err != nil {
		return err
	}
	if err := c.waitAction(ctx, set.Action); err != nil {
		return err
	}
	if ttl == 0 {
		return nil
	}
	var changed actionResponse
	if err := c.do(ctx, http.MethodPost, setPath+"/change_ttl", map[string]any{"ttl": ttl}, &changed); err != nil {
		return err
	}
	return c.waitAction(ctx, changed.Action)
}

// DeleteRecords implements providers.Provider. A record without values removes
// its whole set; a record with values removes only those values.
func (c *Client) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	for _, r := range records {
		if err := c.deleteSet(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) deleteSet(ctx context.Context, r managerapi.Record) error {
	typ := strings.ToUpper(r.Type)
	name, err := c.relativeName(r.Name)
	if err != nil {
		return err
	}
	var resp actionResponse
	if len(r.Values) == 0 {
		err = c.do(ctx, http.MethodDelete, c.zonePath("rrsets", name, typ), nil, &resp)
	} else {
		path := c.zonePath("rrsets", name, typ, "actions") + "/remove_records"
		err = c.do(ctx, http.MethodPost, path, map[string]any{"records": encodeValues(typ, r.Values)}, &resp)
	}
	if err != nil {
		var he *httpError
		if errors.As(err, &he) && he.status == http.StatusNotFound {
			// A missing set is already deleted, but a missing zone is an error.
			return c.zoneOrGone(ctx)
		}
		return err
	}
	return c.waitAction(ctx, resp.Action)
}

// zoneOrGone returns nil when the zone exists and zone_not_found otherwise.
func (c *Client) zoneOrGone(ctx context.Context) error {
	err := c.do(ctx, http.MethodGet, c.zonePath(), nil, nil)
	return err
}

// waitAction polls an asynchronous action until it succeeds or fails.
func (c *Client) waitAction(ctx context.Context, a *apiAction) error {
	for i := 0; a != nil && a.Status == actionRunning; i++ {
		if i >= maxPolls {
			return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the provider did not finish the change in time"}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("hetzner: waiting for action: %w", ctx.Err())
		case <-time.After(c.pollInterval):
		}
		var resp actionResponse
		if err := c.do(ctx, http.MethodGet, "/actions/"+strconv.FormatInt(a.ID, 10), nil, &resp); err != nil {
			return err
		}
		a = resp.Action
	}
	if a != nil && a.Status == actionError {
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the provider failed to apply the change"}
	}
	return nil
}

// httpError carries the HTTP status of a failed call next to the protocol error.
type httpError struct {
	pe      *managerapi.Error
	status  int
	apiCode string
}

func (e *httpError) Error() string { return e.pe.Error() }

func (e *httpError) Unwrap() error { return e.pe }

// do sends one request and decodes a JSON response into out (when not nil).
// Failures are returned as *httpError wrapping a *managerapi.Error.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("hetzner: encode request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("hetzner: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("hetzner: request canceled: %w", ctx.Err())
		}
		// The transport error text can name hosts, so it is not passed on.
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "request to the Hetzner API failed"}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "reading the Hetzner API response failed"}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
		return c.classify(resp, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the Hetzner API returned an unreadable response"}
	}
	return nil
}

// classify maps an HTTP failure to a protocol error. Messages are fixed text and
// never include the token or provider text.
func (c *Client) classify(resp *http.Response, raw []byte) error {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	pe := &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the Hetzner API returned HTTP " + strconv.Itoa(resp.StatusCode)}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		pe = &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the Hetzner API rejected the API token"}
	case http.StatusForbidden:
		pe = &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the API token has no permission for this change"}
	case http.StatusNotFound:
		pe = &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "the Hetzner project has no such zone"}
	case http.StatusTooManyRequests:
		pe = &managerapi.Error{
			Code:              managerapi.CodeRateLimited,
			Message:           "the Hetzner API rate limit was reached",
			RetryAfterSeconds: c.retryAfter(resp.Header),
		}
	}
	return &httpError{pe: pe, status: resp.StatusCode, apiCode: env.Error.Code}
}

// retryAfter reads Retry-After (seconds), then RateLimit-Reset (UNIX time).
func (c *Client) retryAfter(h http.Header) int {
	if n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && n > 0 {
		return min(n, maxRetryAfter)
	}
	if ts, err := strconv.Atoi(strings.TrimSpace(h.Get("RateLimit-Reset"))); err == nil {
		d := time.Unix(int64(ts), 0).Sub(c.now())
		if d > maxRetryAfter*time.Second {
			return maxRetryAfter
		}
		if d > 0 {
			return int(d.Seconds()) + 1
		}
	}
	return 1
}

// zonePath builds /zones/<origin>[/segments...] with every segment escaped.
func (c *Client) zonePath(segments ...string) string {
	p := "/zones/" + url.PathEscape(c.origin)
	for _, s := range segments {
		p += "/" + url.PathEscape(s)
	}
	return p
}

// relativeName turns an FQDN into the zone-relative name the API uses ("@" is
// the apex). A name outside the zone is an invalid request: trimming nothing
// off it would write it under the zone instead.
func (c *Client) relativeName(name string) (string, error) {
	name = dnsname.Canonical(name)
	if name == c.origin || name == apexName || name == "" {
		return apexName, nil
	}
	rel, inside := strings.CutSuffix(name, "."+c.origin)
	if !inside {
		return "", &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "record name is outside the zone"}
	}
	return rel, nil
}

// absoluteName turns an API RRSet name into an FQDN without a trailing dot.
func (c *Client) absoluteName(name string) string {
	name = strings.ToLower(name)
	if name == apexName || name == "" {
		return c.origin
	}
	return name + "." + c.origin
}

// clampTTL returns 0 (zone default) for an unset TTL and at least the API minimum otherwise.
func clampTTL(ttl int) int {
	if ttl <= 0 {
		return 0
	}
	return max(ttl, minTTL)
}

func encodeValues(typ string, values []string) []apiRecord {
	out := make([]apiRecord, 0, len(values))
	for _, v := range values {
		if typ == "TXT" {
			v = quoteTXT(v)
		}
		out = append(out, apiRecord{Value: v})
	}
	return out
}

// quoteTXT writes a TXT value in zone file form: one or more quoted strings of
// at most 255 bytes. A value that is already a single quoted string is kept;
// anything else has its backslashes and quotes escaped.
func quoteTXT(v string) string {
	if isQuotedTXT(v) {
		return v
	}
	var parts []string
	for {
		chunk := v
		if len(chunk) > maxTXTChunk {
			chunk = chunk[:maxTXTChunk]
		}
		v = v[len(chunk):]
		parts = append(parts, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(chunk)+`"`)
		if v == "" {
			return strings.Join(parts, " ")
		}
	}
}

// isQuotedTXT reports whether v is one complete quoted string: it starts and
// ends with a double quote and holds no unescaped double quote in between.
func isQuotedTXT(v string) bool {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return false
	}
	inner := v[1 : len(v)-1]
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\\':
			if i+1 >= len(inner) {
				// The closing quote is escaped, so the string is not closed.
				return false
			}
			i++
		case '"':
			return false
		}
	}
	return true
}

// unquoteTXT reverses quoteTXT: the quoted strings of a value are joined and
// unescaped. A value that is not a quoted string list is returned unchanged.
func unquoteTXT(v string) string {
	s := strings.TrimSpace(v)
	if !strings.HasPrefix(s, `"`) {
		return v
	}
	var sb strings.Builder
	for s != "" {
		if s[0] != '"' {
			return v
		}
		i := 1
		closed := false
		for i < len(s) {
			ch := s[i]
			if ch == '\\' && i+1 < len(s) {
				sb.WriteByte(s[i+1])
				i += 2
				continue
			}
			if ch == '"' {
				closed = true
				i++
				break
			}
			sb.WriteByte(ch)
			i++
		}
		if !closed {
			return v
		}
		s = strings.TrimSpace(s[i:])
	}
	return sb.String()
}
