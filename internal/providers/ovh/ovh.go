// Package ovh is the OVH DNS provider built on github.com/libdns/ovh. It manages
// zones hosted at OVHcloud through the OVH API with an application key, an
// application secret and a consumer key. Each record set is read and written
// through the library's per-record calls, which go-ovh sends as signed requests.
package ovh

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/libdns/libdns"
	libovh "github.com/libdns/ovh"
	goovh "github.com/ovh/go-ovh/ovh"
)

// Keys of the credentials Secret. endpoint is an OVH endpoint name such as
// ovh-eu (go-ovh's Endpoints map); the other three are the OVH API credentials.
const (
	KeyEndpoint          = "endpoint"
	KeyApplicationKey    = "applicationKey"
	KeyApplicationSecret = "applicationSecret"
	KeyConsumerKey       = "consumerKey"

	// defaultRetryAfterSeconds is sent with rate_limited. go-ovh does not expose
	// the Retry-After header of an error response, so a fixed back-off is used.
	defaultRetryAfterSeconds = 60

	// recordRaceMessage is the fixed text for a 404 on one record id during a
	// record operation. The record was listed, then gone before it was read or
	// deleted; the zone itself still exists.
	recordRaceMessage = "record changed during the operation; retry"
)

// recordStore is the part of the libdns OVH provider this package uses: the
// libdns getter, setter and deleter. *libovh.Provider satisfies it; tests inject
// a fake or an httptest-backed provider.
type recordStore interface {
	GetRecords(ctx context.Context, zone string) ([]libdns.Record, error)
	SetRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error)
	DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error)
}

// zoneAPI is the part of the go-ovh client this package calls itself: the zone
// refresh that publishes changes, and the zone read that tells a missing zone
// from a record that vanished. *goovh.Client satisfies it.
type zoneAPI interface {
	GetWithContext(ctx context.Context, url string, resType interface{}) error
	PostWithContext(ctx context.Context, url string, reqBody, resType interface{}) error
}

// Client is a providers.Provider for one zone on OVHcloud.
type Client struct {
	origin string
	api    recordStore
	zone   zoneAPI
}

var _ providers.Provider = (*Client)(nil)

// New builds the Client for the zone origin (FQDN) from the credentials Secret
// data. Errors name the missing key, never its value.
func New(origin string, creds map[string][]byte) (*Client, error) {
	return newClient(origin, creds, "")
}

// newClient is New with an optional API base URL. A non-empty baseURL replaces
// the endpoint's API address; tests use it to point the library at an httptest
// server. The endpoint name is still validated.
func newClient(origin string, creds map[string][]byte, baseURL string) (*Client, error) {
	origin = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(origin)), ".")
	if origin == "" {
		return nil, errors.New("ovh: zone origin is empty")
	}
	endpoint := strings.TrimSpace(string(creds[KeyEndpoint]))
	appKey := strings.TrimSpace(string(creds[KeyApplicationKey]))
	appSecret := strings.TrimSpace(string(creds[KeyApplicationSecret]))
	consumerKey := strings.TrimSpace(string(creds[KeyConsumerKey]))
	var missing []string
	if _, known := goovh.Endpoints[endpoint]; !known {
		missing = append(missing, KeyEndpoint+" (an OVH endpoint name such as ovh-eu)")
	}
	if appKey == "" {
		missing = append(missing, KeyApplicationKey)
	}
	if appSecret == "" {
		missing = append(missing, KeyApplicationSecret)
	}
	if consumerKey == "" {
		missing = append(missing, KeyConsumerKey)
	}
	if len(missing) > 0 {
		return nil, credentialsError("credentials secret has missing or invalid keys: " + strings.Join(missing, ", "))
	}
	if baseURL != "" {
		endpoint = baseURL
	}
	// The go-ovh client is built from the same endpoint and credentials as the
	// library's own client, so the zone refresh is signed the same way.
	api, err := goovh.NewClient(endpoint, appKey, appSecret, consumerKey)
	if err != nil {
		return nil, &managerapi.Error{Code: managerapi.CodeProviderError, Message: "could not set up the OVH API client"}
	}
	return &Client{
		origin: origin,
		api: &libovh.Provider{
			Endpoint:          endpoint,
			ApplicationKey:    appKey,
			ApplicationSecret: appSecret,
			ConsumerKey:       consumerKey,
		},
		zone: api,
	}, nil
}

// Origin implements providers.Provider.
func (c *Client) Origin() string { return c.origin }

// GetRecords implements providers.Provider. The library reads one record per
// OVH record ID; those are grouped here into one set per name and type.
func (c *Client) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	recs, err := c.api.GetRecords(ctx, c.origin)
	if err != nil {
		return nil, c.apiError(ctx, err)
	}
	type setID struct{ name, typ string }
	var order []setID
	sets := map[setID]*managerapi.Record{}
	for _, rec := range recs {
		rr := rec.RR()
		id := setID{
			name: strings.TrimSuffix(strings.ToLower(libdns.AbsoluteName(rr.Name, c.origin)), "."),
			typ:  strings.ToUpper(rr.Type),
		}
		set, ok := sets[id]
		if !ok {
			ttl, err := ttlSeconds(rr.TTL)
			if err != nil {
				return nil, err
			}
			set = &managerapi.Record{Name: id.name, Type: id.typ, TTL: ttl}
			sets[id] = set
			order = append(order, id)
		}
		set.Values = append(set.Values, normalizeValue(id.typ, rr.Data))
	}
	out := make([]managerapi.Record, 0, len(order))
	for _, id := range order {
		out = append(out, *sets[id])
	}
	return out, nil
}

// PutRecords implements providers.Provider: each named set is replaced by the
// library's SetRecords, which adds missing values and removes the others. The
// zone is then published even when nothing was added, because the library
// refreshes only after an addition and a removal-only change would stay
// unpublished.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	var recs []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			return fmt.Errorf("ovh: record %s %s has no values", r.Name, r.Type)
		}
		for _, v := range r.Values {
			rec, err := c.rr(r, normalizeValue(strings.ToUpper(r.Type), v))
			if err != nil {
				return err
			}
			recs = append(recs, rec)
		}
	}
	if _, err := c.api.SetRecords(ctx, c.origin, recs); err != nil {
		return c.apiError(ctx, err)
	}
	return c.publishZone(ctx)
}

// DeleteRecords implements providers.Provider. A record without values removes
// its whole set; a record with values removes only those values. The zone is
// published afterwards for the same reason as in PutRecords.
func (c *Client) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	var recs []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			rec, err := c.rr(r, "")
			if err != nil {
				return err
			}
			recs = append(recs, rec)
			continue
		}
		for _, v := range r.Values {
			rec, err := c.rr(r, normalizeValue(strings.ToUpper(r.Type), v))
			if err != nil {
				return err
			}
			recs = append(recs, rec)
		}
	}
	if _, err := c.api.DeleteRecords(ctx, c.origin, recs); err != nil {
		return c.apiError(ctx, err)
	}
	return c.publishZone(ctx)
}

// publishZone posts the zone refresh that makes the change live. A 404 here is
// about the zone itself, so classify maps it to zone_not_found.
func (c *Client) publishZone(ctx context.Context) error {
	if err := c.zone.PostWithContext(ctx, zoneURL(c.origin)+"/refresh", nil, nil); err != nil {
		return classify(err)
	}
	return nil
}

// apiError maps an error from the library's record calls. The library does not
// say which request answered 404, and a 404 on one record id (the record vanished
// between the list and the read or delete) is not an unknown zone. So a 404 is
// checked with one zone read: only a 404 there is zone_not_found. Otherwise the
// zone exists and the record changed under the operation, which is reported as
// provider_error with the fixed text recordRaceMessage. Other errors go to classify.
func (c *Client) apiError(ctx context.Context, err error) error {
	var apiErr *goovh.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != http.StatusNotFound {
		return classify(err)
	}
	var zone map[string]any
	if zerr := c.zone.GetWithContext(ctx, zoneURL(c.origin), &zone); zerr != nil {
		return classify(zerr)
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: recordRaceMessage}
}

// rr converts one value of a managerapi record to the library's form. The name
// must be the zone origin or a name under it; anything else is invalid_request.
func (c *Client) rr(r managerapi.Record, data string) (libdns.RR, error) {
	name, err := c.relativeName(r.Name)
	if err != nil {
		return libdns.RR{}, err
	}
	return libdns.RR{
		Name: name,
		TTL:  time.Duration(r.TTL) * time.Second,
		Type: strings.ToUpper(r.Type),
		Data: data,
	}, nil
}

// relativeName maps an absolute record name to the OVH subDomain form. The
// comparison ignores case and trailing dots. A name outside the zone is refused
// here, because libdns.RelativeName would pass it through unchanged.
func (c *Client) relativeName(name string) (string, error) {
	n := strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".")
	if n != c.origin && !strings.HasSuffix(n, "."+c.origin) {
		return "", &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "record name is not inside the zone"}
	}
	return libdns.RelativeName(n, c.origin), nil
}

// normalizeValue drops the trailing dot of a fully qualified target in the
// record types whose data holds a name (CNAME, MX, NS, PTR, SRV). OVH stores
// the target without it, so the library's value match only succeeds on the
// trimmed form, on both the requested side and the stored side.
func normalizeValue(typ, data string) string {
	switch typ {
	case "CNAME", "MX", "NS", "PTR", "SRV":
		if len(data) > 1 {
			return strings.TrimSuffix(data, ".")
		}
	}
	return data
}

// zoneURL is the API path of the zone.
func zoneURL(origin string) string { return "/domain/zone/" + origin }

// ttlSeconds converts a libdns TTL to whole seconds for the wire type, refusing
// values that do not fit in an int32 (gosec G115).
func ttlSeconds(d time.Duration) (int, error) {
	s := int64(d / time.Second)
	if s < 0 || s > math.MaxInt32 {
		return 0, fmt.Errorf("ovh: record TTL %d seconds is out of range", s)
	}
	return int(s), nil
}

// classify maps library and API errors to protocol codes. Messages never include
// the keys or the provider's error text; the library's detail stays out of the
// response. A 404 maps to zone_not_found, so it is only correct for a request
// that targets the zone itself; record-level callers go through apiError.
func classify(err error) error {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me
	}
	var apiErr *goovh.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case 401:
			return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "OVH rejected the application or consumer key"}
		case 403:
			return &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the OVH consumer key may not change records of this zone"}
		case 404:
			return &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "OVH does not serve this zone"}
		case 429:
			return &managerapi.Error{
				Code:              managerapi.CodeRateLimited,
				Message:           "the OVH API rate limit was reached",
				RetryAfterSeconds: defaultRetryAfterSeconds,
			}
		}
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: fmt.Sprintf("the OVH API returned HTTP status %d", apiErr.Code)}
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "request to the OVH API failed"}
}

func credentialsError(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: msg}
}
