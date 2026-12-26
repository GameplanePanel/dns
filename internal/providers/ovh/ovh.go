// Package ovh is the OVH DNS provider built on github.com/libdns/ovh. It manages
// zones hosted at OVHcloud through the OVH API with an application key, an
// application secret and a consumer key. Each record set is read and written
// through the library's per-record calls, which go-ovh sends as signed requests.
package ovh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/libdns/libdns"
	libovh "github.com/libdns/ovh"
	goovh "github.com/ovh/go-ovh/ovh"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/rrset"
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

	// minTTL is the lowest TTL the library sends; it raises lower ones to it.
	minTTL = 60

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

// recordUpdater changes one stored record in place. The library has no call for
// it, so a TTL change goes through the go-ovh client. It is apart from zoneAPI
// because only the TTL update needs it; a zoneAPI without it keeps the TTLs.
type recordUpdater interface {
	PutWithContext(ctx context.Context, url string, reqBody, resType interface{}) error
}

var _ recordUpdater = (*goovh.Client)(nil)

// storedRecord is the part of an OVH record the TTL update reads.
type storedRecord struct {
	FieldType string `json:"fieldType"`
	SubDomain string `json:"subDomain"`
	TTL       int64  `json:"ttl"`
}

// ttlUpdate is the body that changes only the TTL of a record.
type ttlUpdate struct {
	TTL int64 `json:"ttl"`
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
	origin = dnsname.Canonical(origin)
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
		return nil, providers.CredentialsError("credentials secret has missing or invalid keys: " + strings.Join(missing, ", "))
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
	return rrset.Group(recs, c.origin, readValue(c.origin))
}

// PutRecords implements providers.Provider: each named set is replaced by the
// library's SetRecords, which adds missing values and removes the others. The
// zone is then published even when nothing was added, because the library
// refreshes only after an addition and a removal-only change would stay
// unpublished.
//
// Ownership markers are set in a call of their own before the other sets, so a
// failure, or the library's rollback after one, never leaves a record without
// its marker.
//
// A write that fails part-way can leave changes stored at OVH. They are
// published too, because the next read lists them as if they were live.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	var markers, others []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			return fmt.Errorf("ovh: record %s %s has no values", r.Name, r.Type)
		}
		for _, v := range r.Values {
			rec, err := c.rr(r, normalizeValue(strings.ToUpper(r.Type), v))
			if err != nil {
				return err
			}
			if isMarker(r.Name) {
				markers = append(markers, rec)
			} else {
				others = append(others, rec)
			}
		}
	}
	for _, recs := range [][]libdns.Record{markers, others} {
		if err := c.setRecords(ctx, recs); err != nil {
			// The write error comes first, so callers read its code.
			return errors.Join(err, c.publishZone(ctx))
		}
	}
	return c.publishZone(ctx)
}

// isMarker reports whether name is the name of an ownership marker.
func isMarker(name string) bool {
	return strings.HasPrefix(dnsname.Canonical(name), owner.MarkerName(""))
}

// setRecords replaces the sets named in recs, then corrects their TTLs. The
// library compares records by name, type and value only, so it keeps a stored
// record with an old TTL. When it added every record, all TTLs are new.
func (c *Client) setRecords(ctx context.Context, recs []libdns.Record) error {
	if len(recs) == 0 {
		return nil
	}
	added, err := c.api.SetRecords(ctx, c.origin, recs)
	if err != nil {
		return c.apiError(ctx, err)
	}
	updater, ok := c.zone.(recordUpdater)
	if !ok || len(added) == len(recs) {
		return nil
	}
	type setID struct{ name, typ string }
	done := map[setID]bool{}
	for _, rec := range recs {
		rr := rec.RR()
		id := setID{name: rr.Name, typ: rr.Type}
		if done[id] {
			continue
		}
		done[id] = true
		if err := c.updateTTL(ctx, updater, rr); err != nil {
			return c.apiError(ctx, err)
		}
	}
	return nil
}

// updateTTL gives every stored record of rr's name and type the TTL of rr. The
// name and type are checked again on each record, because OVH's list filters
// are pattern matches.
func (c *Client) updateTTL(ctx context.Context, updater recordUpdater, rr libdns.RR) error {
	subDomain := rr.Name
	if subDomain == "@" {
		subDomain = ""
	}
	want := max(int64(rr.TTL/time.Second), minTTL)
	recordsURL := zoneURL(c.origin) + "/record"
	filter := url.Values{"fieldType": {rr.Type}, "subDomain": {subDomain}}
	var ids []int64
	if err := c.zone.GetWithContext(ctx, recordsURL+"?"+filter.Encode(), &ids); err != nil {
		return fmt.Errorf("ovh: list records: %w", err)
	}
	for _, id := range ids {
		recordURL := recordsURL + "/" + strconv.FormatInt(id, 10)
		var stored storedRecord
		if err := c.zone.GetWithContext(ctx, recordURL, &stored); err != nil {
			return fmt.Errorf("ovh: read record: %w", err)
		}
		if stored.FieldType != rr.Type || stored.SubDomain != subDomain || stored.TTL == want {
			continue
		}
		if err := updater.PutWithContext(ctx, recordURL, ttlUpdate{TTL: want}, nil); err != nil {
			return fmt.Errorf("ovh: update record TTL: %w", err)
		}
	}
	return nil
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

// normalizeValue puts the value of a record that holds a name (CNAME, MX, NS,
// PTR, SRV) in the form that is written to OVH and compared with what it stores.
//
// OVH reads a target without a trailing dot as relative to the zone and appends
// the zone to it, so an SRV target always keeps its dot. SRV is the only one of
// these types the hub publishes; the others are compared without the dot.
func normalizeValue(typ, data string) string {
	switch typ {
	case "SRV":
		return strings.TrimSuffix(data, ".") + "."
	case "CNAME", "MX", "NS", "PTR":
		if len(data) > 1 {
			return strings.TrimSuffix(data, ".")
		}
	}
	return data
}

// readValue returns the function that gives the hub a stored value. An SRV
// target stored without a trailing dot is returned as OVH serves it, with the
// zone appended, so the hub sees that it differs from the wanted one and
// writes it again.
func readValue(origin string) func(typ, data string) string {
	return func(typ, data string) string {
		if typ == "SRV" && !strings.HasSuffix(data, ".") {
			return data + "." + origin + "."
		}
		return normalizeValue(typ, data)
	}
}

// zoneURL is the API path of the zone.
func zoneURL(origin string) string { return "/domain/zone/" + origin }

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
