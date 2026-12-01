// Package cloudflare is the Cloudflare DNS provider built on
// github.com/libdns/cloudflare. The library has no base URL option and drops
// some lookup errors, so this package routes every request through its own
// HTTP client (which maps error statuses) and checks each library call for a
// failed request before it reports success.
package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	libcf "github.com/libdns/cloudflare"
	"github.com/libdns/libdns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
)

// KeyAPIToken is the credentials Secret key of the Cloudflare API token. The
// token needs Zone.DNS:Edit on the zone (and Zone:Read for the zone lookup).
const KeyAPIToken = "apiToken"

const (
	httpTimeout  = 30 * time.Second
	maxErrorBody = 64 << 10

	// Cloudflare error codes that mean the token itself is not valid.
	cfInvalidToken   = 1000
	cfAuthentication = 10000
)

// zoneCountPattern matches the library's error when the zone lookup finds no zone.
var zoneCountPattern = regexp.MustCompile(`^expected 1 zone, got 0 for `)

// httpDoer is the HTTP client the library's requests go through.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Client is a providers.Provider for one zone on Cloudflare.
type Client struct {
	origin string
	p      *libcf.Provider

	// httpClient performs every request. Tests replace it to point the library
	// at an httptest server; production uses a client with a timeout.
	httpClient httpDoer

	// mu serializes library calls, so apiErr belongs to exactly one call.
	mu sync.Mutex
	// apiErr is the first error status of the current library call.
	apiErr error
}

var _ providers.Provider = (*Client)(nil)

// New builds the Client for the zone origin (FQDN) from the credentials Secret
// data. Errors name the missing key, never its value.
func New(origin string, creds map[string][]byte) (*Client, error) {
	origin = fqdn(origin)
	if origin == "" {
		return nil, errors.New("cloudflare: zone origin is empty")
	}
	token := strings.TrimSpace(string(creds[KeyAPIToken]))
	if token == "" {
		return nil, credentialsError("credentials secret has missing or invalid keys: " + KeyAPIToken)
	}
	c := &Client{
		origin:     origin,
		httpClient: &http.Client{Timeout: httpTimeout},
	}
	c.p = &libcf.Provider{APIToken: token, HTTPClient: statusDoer{c: c}}
	return c, nil
}

// Origin implements providers.Provider.
func (c *Client) Origin() string { return c.origin }

// GetRecords implements providers.Provider: one list of the zone, grouped into
// record sets.
func (c *Client) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	var all []libdns.Record
	err := c.call(func() error {
		var err error
		all, err = c.p.GetRecords(ctx, c.origin)
		return err
	})
	if err != nil {
		return nil, err
	}
	return c.groupRecords(all)
}

// PutRecords implements providers.Provider. Each named set is deleted and then
// created again, because the library's SetRecords cannot replace a set with
// several values. The swap is not atomic: a failure between the delete and the
// create leaves the set empty until the next put.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	if len(records) == 0 {
		return nil
	}
	var sets [][]libdns.Record
	replaced := make([]managerapi.Record, 0, len(records))
	seen := map[setKey]bool{}
	for _, r := range records {
		if len(r.Values) == 0 {
			return fmt.Errorf("cloudflare: record %s %s has no values", r.Name, r.Type)
		}
		k := keyOf(r.Name, r.Type)
		if seen[k] {
			return fmt.Errorf("cloudflare: record set %s %s is listed twice", r.Name, r.Type)
		}
		seen[k] = true
		replaced = append(replaced, managerapi.Record{Name: r.Name, Type: r.Type})
		var set []libdns.Record
		for _, v := range r.Values {
			rec, err := c.rr(r, v)
			if err != nil {
				return err
			}
			set = append(set, rec)
		}
		sets = append(sets, set)
	}
	return c.call(func() error {
		all, err := c.p.GetRecords(ctx, c.origin)
		if err != nil {
			return err
		}
		if old := selectRecords(all, replaced, c.origin); len(old) > 0 {
			if _, err := c.p.DeleteRecords(ctx, c.origin, old); err != nil {
				return err
			}
		}
		// Create the sets in reverse. The caller lists each record before its
		// ownership marker, so the marker is written first: a partial failure
		// never leaves a record without its marker.
		for i := len(sets) - 1; i >= 0; i-- {
			if _, err := c.p.AppendRecords(ctx, c.origin, sets[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteRecords implements providers.Provider. A record without values removes
// its whole set; a record with values removes only the values it names that
// exist. Values that are not present are skipped.
func (c *Client) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	if len(records) == 0 {
		return nil
	}
	return c.call(func() error {
		all, err := c.p.GetRecords(ctx, c.origin)
		if err != nil {
			return err
		}
		doomed := selectRecords(all, records, c.origin)
		if len(doomed) == 0 {
			return nil
		}
		_, err = c.p.DeleteRecords(ctx, c.origin, doomed)
		return err
	})
}

// call runs one library call and returns its error, classified. An error status
// seen during the call wins over the library's result, because the library
// returns no error for some failed TXT lookups.
func (c *Client) call(op func() error) (err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiErr = nil
	defer func() {
		// The library dereferences result_info before its nil check, so a malformed
		// response can panic inside op. Report it as a provider error.
		if recover() != nil {
			err = &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the Cloudflare API request failed"}
		}
		c.apiErr = nil
	}()
	err = op()
	if c.apiErr != nil {
		err = c.apiErr
	}
	if err == nil {
		return nil
	}
	return classify(err)
}

// rr converts one value of a record set into the library's typed record.
// Values that do not parse for their type are invalid requests.
func (c *Client) rr(r managerapi.Record, data string) (libdns.Record, error) {
	typ := strings.ToUpper(r.Type)
	name := strings.TrimRight(fqdn(r.Name), ".")
	if name != c.origin && !strings.HasSuffix(name, "."+c.origin) {
		return nil, &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "record name is outside the zone"}
	}
	// Cloudflare accepts 1 (automatic) or 60 to 86400 seconds.
	secs := r.TTL
	switch {
	case secs <= 0:
		secs = 1
	case secs >= 2 && secs < 60:
		secs = 60
	case secs > 86400:
		secs = 86400
	}
	ttl := time.Duration(secs) * time.Second
	rec, err := libdns.RR{
		Name: libdns.RelativeName(name, c.origin),
		TTL:  ttl,
		Type: typ,
		Data: data,
	}.Parse()
	if err != nil {
		return nil, &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "record value does not match type " + typ}
	}
	return rec, nil
}

func (c *Client) groupRecords(all []libdns.Record) ([]managerapi.Record, error) {
	var order []setKey
	sets := map[setKey]*managerapi.Record{}
	for _, rec := range all {
		rr := rec.RR()
		k := keyOf(libdns.AbsoluteName(rr.Name, c.origin), rr.Type)
		set, ok := sets[k]
		if !ok {
			ttl, err := ttlSeconds(rr.TTL)
			if err != nil {
				return nil, err
			}
			set = &managerapi.Record{Name: k.name, Type: k.typ, TTL: ttl}
			sets[k] = set
			order = append(order, k)
		}
		set.Values = append(set.Values, rr.Data)
	}
	out := make([]managerapi.Record, 0, len(order))
	for _, k := range order {
		out = append(out, *sets[k])
	}
	return out, nil
}

// setKey identifies a record set by lower-case name and upper-case type.
type setKey struct {
	name string
	typ  string
}

func keyOf(name, typ string) setKey {
	return setKey{name: fqdn(name), typ: strings.ToUpper(typ)}
}

// selectRecords returns the library records that belong to the named sets. A
// set named without values selects every record of the set; otherwise only the
// records whose data equals one of the named values are selected. A trailing dot
// on either side of the comparison is ignored.
func selectRecords(all []libdns.Record, sets []managerapi.Record, origin string) []libdns.Record {
	type selection struct {
		whole  bool
		values map[string]bool
	}
	picks := map[setKey]*selection{}
	for _, r := range sets {
		k := keyOf(r.Name, r.Type)
		s, ok := picks[k]
		if !ok {
			s = &selection{values: map[string]bool{}}
			picks[k] = s
		}
		if len(r.Values) == 0 {
			s.whole = true
		}
		for _, v := range r.Values {
			s.values[strings.TrimSuffix(v, ".")] = true
		}
	}
	var out []libdns.Record
	for _, rec := range all {
		rr := rec.RR()
		s, ok := picks[keyOf(libdns.AbsoluteName(rr.Name, origin), rr.Type)]
		if ok && (s.whole || s.values[strings.TrimSuffix(rr.Data, ".")]) {
			out = append(out, rec)
		}
	}
	return out
}

// fqdn lower-cases a name and drops a trailing dot.
func fqdn(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// ttlSeconds converts a TTL to whole seconds, refusing values an int32 cannot hold.
func ttlSeconds(d time.Duration) (int, error) {
	secs := int64(d / time.Second)
	if secs < 0 || secs > math.MaxInt32 {
		return 0, fmt.Errorf("cloudflare: TTL %d seconds is out of range", secs)
	}
	return int(secs), nil
}

// statusDoer is the library's HTTP client. It turns every error status into a
// *managerapi.Error, records it on the Client and returns it, so the library
// stops at that request.
type statusDoer struct {
	c *Client
}

// Do implements httpDoer for the library.
func (s statusDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := s.c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusBadRequest {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	apiErr := httpStatusError(resp.StatusCode, resp.Header.Get("Retry-After"), errorCodes(resp.Body))
	if s.c.apiErr == nil {
		s.c.apiErr = apiErr
	}
	return nil, apiErr
}

// errorCodes returns the Cloudflare error codes of a failed response. The body
// is never echoed.
func errorCodes(body io.Reader) []int {
	var env struct {
		Errors []struct {
			Code int `json:"code"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxErrorBody)).Decode(&env); err != nil {
		return nil
	}
	codes := make([]int, 0, len(env.Errors))
	for _, e := range env.Errors {
		codes = append(codes, e.Code)
	}
	return codes
}

// httpStatusError maps an error status of the Cloudflare API to a protocol code.
func httpStatusError(status int, retryAfter string, codes []int) error {
	switch status {
	case http.StatusUnauthorized:
		return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the Cloudflare API token was rejected"}
	case http.StatusForbidden:
		for _, code := range codes {
			if code == cfInvalidToken || code == cfAuthentication {
				return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the Cloudflare API token was rejected"}
			}
		}
		return &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the Cloudflare API token may not access this zone's DNS records"}
	case http.StatusNotFound:
		return &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "the Cloudflare zone was not found"}
	case http.StatusTooManyRequests:
		return &managerapi.Error{
			Code:              managerapi.CodeRateLimited,
			Message:           "the Cloudflare API rate limit was reached",
			RetryAfterSeconds: retryAfterSeconds(retryAfter),
		}
	default:
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: fmt.Sprintf("the Cloudflare API returned HTTP %d", status)}
	}
}

// retryAfterSeconds reads a Retry-After header given in seconds, or 0 when absent or unusable.
func retryAfterSeconds(h string) int {
	n, err := strconv.ParseInt(strings.TrimSpace(h), 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt32 {
		return 0
	}
	return int(n)
}

// classify maps library errors that are not protocol errors to protocol codes.
// Messages never include the token.
func classify(err error) error {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me
	}
	if zoneCountPattern.MatchString(err.Error()) {
		return &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "zone not found, or the token cannot read zones"}
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the Cloudflare API request failed"}
}

func credentialsError(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: msg}
}
