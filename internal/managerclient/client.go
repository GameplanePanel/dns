// Package managerclient is the hub side of the manager protocol: an HTTPS
// client for the routes that internal/managerapi serves.
package managerclient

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

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const (
	defaultClientTimeout = 60 * time.Second
	maxResponseBytes     = 8 << 20
	maxErrorBytes        = 64 << 10
)

// Client is the hub side of the protocol. It implements managerapi.Manager
// with JSON over HTTPS.
// Failed calls return *managerapi.Error when the manager sent a JSON error body.
type Client struct {
	base *url.URL
	hc   *http.Client
}

var (
	_ managerapi.Manager            = (*Client)(nil)
	_ managerapi.CredentialsDeleter = (*Client)(nil)
)

// NewClient returns a Client for the manager at the https baseURL (for example
// "https://dns-cloudflare.gameplane-system.svc:8443"). A nil hc uses a client
// with a 60 second timeout; the hub passes one built with TLSConfigClient.
func NewClient(baseURL string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("managerclient: parse base URL: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("managerclient: base URL %q needs the https scheme and a host", baseURL)
	}
	if hc == nil {
		hc = &http.Client{Timeout: defaultClientTimeout}
	}
	return &Client{base: u, hc: hc}, nil
}

// Health implements Manager.
func (c *Client) Health(ctx context.Context) (managerapi.HealthResponse, error) {
	var out managerapi.HealthResponse
	err := c.do(ctx, http.MethodGet, c.endpoint(nil, "v1", "health"), nil, &out)
	return out, err
}

// CheckZone implements Manager.
func (c *Client) CheckZone(ctx context.Context, zone string) (managerapi.CheckResponse, error) {
	var out managerapi.CheckResponse
	err := c.do(ctx, http.MethodPost, c.endpoint(nil, "v1", "zones", zone, "check"), nil, &out)
	return out, err
}

// Records implements Manager.
func (c *Client) Records(ctx context.Context, zone, name, recordType string) (managerapi.RecordsResponse, error) {
	q := url.Values{"name": {name}, "type": {recordType}}
	var out managerapi.RecordsResponse
	err := c.do(ctx, http.MethodGet, c.endpoint(q, "v1", "zones", zone, "records"), nil, &out)
	return out, err
}

// Owned implements Manager.
func (c *Client) Owned(ctx context.Context, zone, cluster string) (managerapi.OwnedResponse, error) {
	q := url.Values{"cluster": {cluster}}
	var out managerapi.OwnedResponse
	err := c.do(ctx, http.MethodGet, c.endpoint(q, "v1", "zones", zone, "owned"), nil, &out)
	return out, err
}

// PutRecord implements Manager.
func (c *Client) PutRecord(ctx context.Context, zone string, req managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	var out managerapi.PutRecordResponse
	err := c.do(ctx, http.MethodPut, c.endpoint(nil, "v1", "zones", zone, "records"), req, &out)
	return out, err
}

// DeleteRecord implements Manager. A 204 response returns nil.
func (c *Client) DeleteRecord(ctx context.Context, zone string, req managerapi.DeleteRecordRequest) error {
	return c.do(ctx, http.MethodDelete, c.endpoint(nil, "v1", "zones", zone, "records"), req, nil)
}

// DeleteCredentials implements managerapi.CredentialsDeleter. A 204 response
// returns nil. A manager that predates the route answers a plain 404, which is
// returned as not_supported like the answer of a manager that does not
// implement the call.
func (c *Client) DeleteCredentials(ctx context.Context, zone string) error {
	err := c.do(ctx, http.MethodDelete, c.endpoint(nil, "v1", "zones", zone, "credentials"), nil, nil)
	var me *managerapi.Error
	if errors.As(err, &me) && me.Code == managerapi.CodeProviderError && me.Message == unexpectedStatus(http.StatusNotFound) {
		return &managerapi.Error{Code: managerapi.CodeNotSupported, Message: "manager does not serve credentials deletion"}
	}
	return err
}

// PutHosted implements Manager.
func (c *Client) PutHosted(ctx context.Context, zone string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	var out managerapi.HostedResponse
	err := c.do(ctx, http.MethodPut, c.endpoint(nil, "v1", "hosted", zone), content, &out)
	return out, err
}

// endpoint joins segments onto the base URL, escaping each segment so that a
// zone name can never add a path separator.
func (c *Client) endpoint(query url.Values, segments ...string) string {
	escaped := make([]string, 0, len(segments))
	for _, s := range segments {
		escaped = append(escaped, url.PathEscape(s))
	}
	u := *c.base
	u.RawPath = strings.TrimSuffix(c.base.EscapedPath(), "/") + "/" + strings.Join(escaped, "/")
	// Path is the decoded form of RawPath, so String() reproduces the escaping.
	decoded, err := url.PathUnescape(u.RawPath)
	if err != nil {
		decoded = u.RawPath
	}
	u.Path = decoded
	u.RawQuery = query.Encode()
	return u.String()
}

func (c *Client) do(ctx context.Context, method, target string, body, out any) error {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("managerclient: encode %s request: %w", method, err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return fmt.Errorf("managerclient: build %s request: %w", method, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("managerclient: %s %s: %w", method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
		return decodeError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("managerclient: decode %s %s response: %w", method, req.URL.Path, err)
	}
	return nil
}

// decodeError turns a non-2xx response into *Error. A body that is not a
// protocol error becomes a provider_error so callers always get *Error.
func decodeError(resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if err != nil {
		return fmt.Errorf("managerclient: read error body: %w", err)
	}
	var e managerapi.Error
	if jsonErr := json.Unmarshal(raw, &e); jsonErr == nil && e.Code != "" {
		if e.RetryAfterSeconds == 0 {
			e.RetryAfterSeconds = retryAfter(resp.Header.Get("Retry-After"))
		}
		return &e
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: unexpectedStatus(resp.StatusCode)}
}

// unexpectedStatus is the message of the provider_error that stands in for a
// non-2xx response without a protocol error body.
func unexpectedStatus(status int) string {
	return fmt.Sprintf("unexpected HTTP status %d", status)
}

func retryAfter(header string) int {
	n, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
