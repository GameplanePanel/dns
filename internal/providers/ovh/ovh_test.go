package ovh

// Proposed test file for internal/providers/ovh (NOT committed; needs human sign-off).
// It drives the real libdns/ovh library and go-ovh client against an httptest server
// that replays the OVH API v1.0 routes the library calls:
//   GET  /1.0/auth/time                                   (go-ovh time delta)
//   GET  /1.0/domain/zone/{zone}                          -> zone (used after a record 404)
//   GET  /1.0/domain/zone/{zone}/record[?fieldType&subDomain]   -> [ids]
//   GET  /1.0/domain/zone/{zone}/record/{id}              -> record
//   POST /1.0/domain/zone/{zone}/record                   -> created record
//   DELETE /1.0/domain/zone/{zone}/record/{id}
//   POST /1.0/domain/zone/{zone}/refresh
// Error bodies follow OVH's {"class","message"} shape with the HTTP status code.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/libdns/libdns"
)

const (
	testZone  = "example.com"
	zonePath  = "/1.0/domain/zone/example.com"
	recordURL = zonePath + "/record"
)

func validCreds() map[string][]byte {
	return map[string][]byte{
		KeyEndpoint:          []byte("ovh-eu"),
		KeyApplicationKey:    []byte("app-key"),
		KeyApplicationSecret: []byte("app-secret"),
		KeyConsumerKey:       []byte("consumer-key"),
	}
}

// wireRecord is the OVH record resource.
type wireRecord struct {
	ID        int64  `json:"id,omitempty"`
	FieldType string `json:"fieldType"`
	SubDomain string `json:"subDomain"`
	TTL       int64  `json:"ttl"`
	Target    string `json:"target"`
}

// fakeOVH is a stateful OVH zone API. failStatus, when non-zero, makes every
// zone call answer with that status. goneRecords, when set, answers 404 for
// every record-id call while the record list still names the ids, which is the
// race where a record disappears between the list and the read or delete.
// refreshes counts the zone refresh calls received.
type fakeOVH struct {
	mu          sync.Mutex
	next        int64
	recs        map[int64]wireRecord
	failStatus  int
	goneRecords bool
	refreshes   int
}

func (f *fakeOVH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/1.0/auth/time" {
		writeJSON(w, http.StatusOK, int64(1700000000))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStatus != 0 {
		writeJSON(w, f.failStatus, map[string]string{"class": "Client::Test", "message": "test failure"})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == zonePath:
		writeJSON(w, http.StatusOK, map[string]string{"name": testZone})
	case r.Method == http.MethodPost && r.URL.Path == zonePath+"/refresh":
		f.refreshes++
		w.WriteHeader(http.StatusOK)
	case r.URL.Path == recordURL && r.Method == http.MethodGet:
		ids := []int64{}
		fieldType := r.URL.Query().Get("fieldType")
		subDomain := r.URL.Query().Get("subDomain")
		for id, rec := range f.recs {
			if (fieldType == "" || rec.FieldType == fieldType) && (r.URL.Query().Get("subDomain") == "" || rec.SubDomain == subDomain) {
				ids = append(ids, id)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		writeJSON(w, http.StatusOK, ids)
	case r.URL.Path == recordURL && r.Method == http.MethodPost:
		var rec wireRecord
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad body"})
			return
		}
		f.next++
		rec.ID = f.next
		f.recs[rec.ID] = rec
		writeJSON(w, http.StatusOK, rec)
	case strings.HasPrefix(r.URL.Path, recordURL+"/"):
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, recordURL+"/"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		rec, ok := f.recs[id]
		switch {
		case f.goneRecords || !ok:
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
		case r.Method == http.MethodGet:
			writeJSON(w, http.StatusOK, rec)
		case r.Method == http.MethodDelete:
			delete(f.recs, id)
			w.WriteHeader(http.StatusOK)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "method"})
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "unknown route"})
	}
}

func (f *fakeOVH) seed(recs ...wireRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range recs {
		f.next++
		rec.ID = f.next
		f.recs[rec.ID] = rec
	}
}

func (f *fakeOVH) setGone(gone bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.goneRecords = gone
}

func (f *fakeOVH) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// newFakeClient returns the fake and a Client whose library talks to it.
func newFakeClient(t *testing.T) (*fakeOVH, *Client) {
	t.Helper()
	f := &fakeOVH{recs: map[int64]wireRecord{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := newClient(testZone, validCreds(), srv.URL+"/1.0")
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	return f, c
}

func assertCode(t *testing.T, err error, code string) *managerapi.Error {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	return me
}

func sameValues(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// --- New validation -------------------------------------------------------

func TestNewRejectsMissingKeys(t *testing.T) {
	for _, key := range []string{KeyEndpoint, KeyApplicationKey, KeyApplicationSecret, KeyConsumerKey} {
		creds := validCreds()
		delete(creds, key)
		_, err := New(testZone, creds)
		assertCode(t, err, managerapi.CodeCredentialsRejected)
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error %q does not name missing key %s", err, key)
		}
	}
}

func TestNewRejectsUnknownEndpointWithoutEchoingIt(t *testing.T) {
	creds := validCreds()
	creds[KeyEndpoint] = []byte("https://evil.example/1.0")
	_, err := New(testZone, creds)
	assertCode(t, err, managerapi.CodeCredentialsRejected)
	if strings.Contains(err.Error(), "evil") {
		t.Errorf("error echoes the endpoint value: %q", err)
	}
}

func TestNewNeverEchoesSecretValues(t *testing.T) {
	creds := validCreds()
	creds[KeyEndpoint] = []byte("bogus-endpoint-value")
	creds[KeyApplicationSecret] = []byte("")
	_, err := New(testZone, creds)
	assertCode(t, err, managerapi.CodeCredentialsRejected)
	for _, secret := range []string{"bogus-endpoint-value", "app-key", "consumer-key"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error echoes %q: %q", secret, err)
		}
	}
}

func TestNewRejectsEmptyOrigin(t *testing.T) {
	if _, err := New("  .", validCreds()); err == nil {
		t.Fatal("New with empty origin: want error")
	}
}

func TestNewNormalizesOrigin(t *testing.T) {
	c, err := New("Example.COM.", validCreds())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := c.Origin(); got != testZone {
		t.Errorf("Origin() = %q, want %q", got, testZone)
	}
}

// --- GetRecords ----------------------------------------------------------

func TestGetRecordsGroupsSets(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.1"},
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.2"},
		wireRecord{FieldType: "TXT", SubDomain: "", TTL: 300, Target: "\"hello\""},
	)
	recs, err := c.GetRecords(context.Background())
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d sets, want 2: %+v", len(recs), recs)
	}
	var mc, apex managerapi.Record
	for _, r := range recs {
		switch r.Name {
		case "mc.example.com":
			mc = r
		case testZone:
			apex = r
		}
	}
	if mc.Type != "A" || mc.TTL != 3600 || !sameValues(mc.Values, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("mc set = %+v", mc)
	}
	if apex.Type != "TXT" || apex.TTL != 300 || !sameValues(apex.Values, []string{"hello"}) {
		t.Errorf("apex set = %+v", apex)
	}
}

// --- PutRecords ----------------------------------------------------------

func TestPutRecordsReplacesSet(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.9"})
	ctx := context.Background()
	err := c.PutRecords(ctx, []managerapi.Record{
		{Name: "mc.example.com", Type: "A", TTL: 3600, Values: []string{"10.0.0.1", "10.0.0.2"}},
	})
	if err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	recs, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 1 || !sameValues(recs[0].Values, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("after put = %+v, want mc A [10.0.0.1 10.0.0.2]", recs)
	}
}

func TestPutRecordsRejectsEmptyValues(t *testing.T) {
	_, c := newFakeClient(t)
	err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "mc.example.com", Type: "A", TTL: 60}})
	if err == nil {
		t.Fatal("PutRecords without values: want error")
	}
}

// TestRemovalOnlyPutPublishesZone covers the case the library does not refresh:
// the put removes a value and adds nothing, so the zone refresh must come from
// this package. Exactly one refresh is expected (the library made none).
func TestRemovalOnlyPutPublishesZone(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.8"},
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.9"},
	)
	ctx := context.Background()
	if got := f.refreshCount(); got != 0 {
		t.Fatalf("refreshes before put = %d, want 0", got)
	}
	err := c.PutRecords(ctx, []managerapi.Record{
		{Name: "mc.example.com", Type: "A", TTL: 3600, Values: []string{"10.0.0.9"}},
	})
	if err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if got := f.refreshCount(); got != 1 {
		t.Errorf("refreshes after removal-only put = %d, want 1", got)
	}
	recs, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 1 || !sameValues(recs[0].Values, []string{"10.0.0.9"}) {
		t.Errorf("after removal-only put = %+v, want mc A [10.0.0.9]", recs)
	}
}

// --- DeleteRecords -------------------------------------------------------

func TestDeleteRecordsWholeSetAndSingleValue(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.1"},
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.2"},
		wireRecord{FieldType: "A", SubDomain: "www", TTL: 3600, Target: "10.0.0.3"},
	)
	ctx := context.Background()
	if err := c.DeleteRecords(ctx, []managerapi.Record{{Name: "mc.example.com", Type: "A", Values: []string{"10.0.0.1"}}}); err != nil {
		t.Fatalf("DeleteRecords one value: %v", err)
	}
	recs, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("after single-value delete = %+v, want mc [10.0.0.2] and www", recs)
	}
	if err := c.DeleteRecords(ctx, []managerapi.Record{{Name: "mc.example.com", Type: "A"}}); err != nil {
		t.Fatalf("DeleteRecords whole set: %v", err)
	}
	recs, err = c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 1 || recs[0].Name != "www.example.com" {
		t.Errorf("after whole-set delete = %+v, want only www", recs)
	}
}

// TestDeleteValueMatchesTrailingDotTarget covers a CNAME delete whose target is
// given fully qualified. OVH stores the target without the trailing dot, so the
// value must be trimmed before the library matches it.
func TestDeleteValueMatchesTrailingDotTarget(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(wireRecord{FieldType: "CNAME", SubDomain: "www", TTL: 3600, Target: "target.example.net"})
	ctx := context.Background()
	err := c.DeleteRecords(ctx, []managerapi.Record{
		{Name: "www.example.com", Type: "CNAME", Values: []string{"target.example.net."}},
	})
	if err != nil {
		t.Fatalf("DeleteRecords: %v", err)
	}
	recs, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 0 {
		t.Errorf("after CNAME delete with trailing dot = %+v, want no records", recs)
	}
}

// --- Name and TTL conversion through a recording store --------------------

type captureStore struct {
	setRecs []libdns.Record
	delRecs []libdns.Record
}

func (s *captureStore) GetRecords(context.Context, string) ([]libdns.Record, error) { return nil, nil }

func (s *captureStore) SetRecords(_ context.Context, _ string, recs []libdns.Record) ([]libdns.Record, error) {
	s.setRecs = recs
	return nil, nil
}

func (s *captureStore) DeleteRecords(_ context.Context, _ string, recs []libdns.Record) ([]libdns.Record, error) {
	s.delRecs = recs
	return nil, nil
}

// zoneRecorder stands in for the go-ovh client and records the zone calls.
type zoneRecorder struct {
	posts []string
}

func (z *zoneRecorder) GetWithContext(context.Context, string, interface{}) error { return nil }

func (z *zoneRecorder) PostWithContext(_ context.Context, url string, _, _ interface{}) error {
	z.posts = append(z.posts, url)
	return nil
}

func TestRelativeNamesAndTypesReachLibrary(t *testing.T) {
	store := &captureStore{}
	zr := &zoneRecorder{}
	c := &Client{origin: testZone, api: store, zone: zr}
	err := c.PutRecords(context.Background(), []managerapi.Record{
		{Name: testZone, Type: "txt", TTL: 60, Values: []string{"a"}},
		{Name: "mc.example.com", Type: "A", TTL: 300, Values: []string{"10.0.0.1"}},
	})
	if err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if len(store.setRecs) != 2 {
		t.Fatalf("library got %d records, want 2", len(store.setRecs))
	}
	apex, sub := store.setRecs[0].RR(), store.setRecs[1].RR()
	if apex.Name != "@" || apex.Type != "TXT" || apex.Data != "a" || apex.TTL != time.Minute {
		t.Errorf("apex record = %+v", apex)
	}
	if sub.Name != "mc" || sub.Type != "A" || sub.TTL != 300*time.Second {
		t.Errorf("sub record = %+v", sub)
	}
	if err := c.DeleteRecords(context.Background(), []managerapi.Record{{Name: "mc.example.com", Type: "A"}}); err != nil {
		t.Fatalf("DeleteRecords: %v", err)
	}
	if len(store.delRecs) != 1 || store.delRecs[0].RR().Data != "" || store.delRecs[0].RR().Name != "mc" {
		t.Errorf("delete record = %+v, want name mc with empty data", store.delRecs)
	}
	if want := []string{zoneURL(testZone) + "/refresh", zoneURL(testZone) + "/refresh"}; !sameValues(zr.posts, want) {
		t.Errorf("zone refresh posts = %v, want one after put and one after delete", zr.posts)
	}
}

// TestDeleteTrimsTrailingDotOnNameTargets checks the value handed to the library
// for CNAME and MX deletes: the trailing dot is gone, and an MX priority stays.
func TestDeleteTrimsTrailingDotOnNameTargets(t *testing.T) {
	store := &captureStore{}
	c := &Client{origin: testZone, api: store, zone: &zoneRecorder{}}
	err := c.DeleteRecords(context.Background(), []managerapi.Record{
		{Name: "www.example.com", Type: "CNAME", Values: []string{"target.example.net."}},
		{Name: testZone, Type: "MX", Values: []string{"10 mail.example.net."}},
	})
	if err != nil {
		t.Fatalf("DeleteRecords: %v", err)
	}
	if len(store.delRecs) != 2 {
		t.Fatalf("library got %d records, want 2", len(store.delRecs))
	}
	if got := store.delRecs[0].RR().Data; got != "target.example.net" {
		t.Errorf("CNAME data = %q, want target.example.net", got)
	}
	if got := store.delRecs[1].RR().Data; got != "10 mail.example.net" {
		t.Errorf("MX data = %q, want 10 mail.example.net", got)
	}
}

// TestNamesOutsideZoneAreInvalidRequest covers names that are not the origin or
// under it. The library would pass them through unchanged, so they are refused
// before any call reaches it.
func TestNamesOutsideZoneAreInvalidRequest(t *testing.T) {
	for _, name := range []string{"evil.example.org", "example.com.evil.org", "xexample.com", ""} {
		store := &captureStore{}
		c := &Client{origin: testZone, api: store, zone: &zoneRecorder{}}
		rec := []managerapi.Record{{Name: name, Type: "A", TTL: 60, Values: []string{"10.0.0.1"}}}
		assertCode(t, c.PutRecords(context.Background(), rec), managerapi.CodeInvalidRequest)
		assertCode(t, c.DeleteRecords(context.Background(), rec), managerapi.CodeInvalidRequest)
		if store.setRecs != nil || store.delRecs != nil {
			t.Errorf("name %q reached the library", name)
		}
	}
}

// TestNamesInsideZoneIgnoreCaseAndTrailingDot checks the accepted spelling of
// an in-zone name: upper case and trailing dots still map to the subDomain.
func TestNamesInsideZoneIgnoreCaseAndTrailingDot(t *testing.T) {
	store := &captureStore{}
	c := &Client{origin: testZone, api: store, zone: &zoneRecorder{}}
	err := c.PutRecords(context.Background(), []managerapi.Record{
		{Name: "MC.Example.COM.", Type: "A", TTL: 60, Values: []string{"10.0.0.1"}},
	})
	if err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if len(store.setRecs) != 1 || store.setRecs[0].RR().Name != "mc" {
		t.Errorf("library got %+v, want one record named mc", store.setRecs)
	}
}

func TestTTLSecondsRange(t *testing.T) {
	if _, err := ttlSeconds(-time.Second); err == nil {
		t.Error("negative TTL: want error")
	}
	if _, err := ttlSeconds(time.Duration(math.MaxInt32+1) * time.Second); err == nil {
		t.Error("TTL above int32: want error")
	}
	if got, err := ttlSeconds(3600 * time.Second); err != nil || got != 3600 {
		t.Errorf("ttlSeconds(3600s) = %d, %v", got, err)
	}
}

// --- Error mapping -------------------------------------------------------

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		status int
		code   string
	}{
		{http.StatusUnauthorized, managerapi.CodeCredentialsRejected},
		{http.StatusForbidden, managerapi.CodeNoWritePermission},
		{http.StatusNotFound, managerapi.CodeZoneNotFound},
		{http.StatusTooManyRequests, managerapi.CodeRateLimited},
		{http.StatusBadRequest, managerapi.CodeProviderError},
		{http.StatusInternalServerError, managerapi.CodeProviderError},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			f, c := newFakeClient(t)
			f.failStatus = tt.status
			_, err := c.GetRecords(context.Background())
			me := assertCode(t, err, tt.code)
			if strings.Contains(me.Message, "test failure") {
				t.Errorf("message echoes provider text: %q", me.Message)
			}
			if tt.status == http.StatusTooManyRequests && me.RetryAfterSeconds != defaultRetryAfterSeconds {
				t.Errorf("RetryAfterSeconds = %d, want %d", me.RetryAfterSeconds, defaultRetryAfterSeconds)
			}
		})
	}
}

func TestErrorMappingOnWriteAndDelete(t *testing.T) {
	f, c := newFakeClient(t)
	f.failStatus = http.StatusForbidden
	ctx := context.Background()
	rec := []managerapi.Record{{Name: "mc.example.com", Type: "A", TTL: 60, Values: []string{"10.0.0.1"}}}
	assertCode(t, c.PutRecords(ctx, rec), managerapi.CodeNoWritePermission)
	assertCode(t, c.DeleteRecords(ctx, rec), managerapi.CodeNoWritePermission)
}

// TestRecordVanishedIsNotZoneNotFound covers a 404 on one record id while the
// zone still exists. It must come back as provider_error with the fixed text,
// never zone_not_found.
func TestRecordVanishedIsNotZoneNotFound(t *testing.T) {
	f, c := newFakeClient(t)
	f.seed(wireRecord{FieldType: "A", SubDomain: "mc", TTL: 3600, Target: "10.0.0.1"})
	f.setGone(true)
	ctx := context.Background()

	_, err := c.GetRecords(ctx)
	me := assertCode(t, err, managerapi.CodeProviderError)
	if me.Message != recordRaceMessage {
		t.Errorf("GetRecords message = %q, want %q", me.Message, recordRaceMessage)
	}

	err = c.DeleteRecords(ctx, []managerapi.Record{{Name: "mc.example.com", Type: "A", Values: []string{"10.0.0.1"}}})
	me = assertCode(t, err, managerapi.CodeProviderError)
	if me.Message != recordRaceMessage {
		t.Errorf("DeleteRecords message = %q, want %q", me.Message, recordRaceMessage)
	}
}

func TestNonAPIErrorIsProviderError(t *testing.T) {
	// Nothing listens on this port, so the library fails at the transport level.
	c, err := newClient(testZone, validCreds(), "http://127.0.0.1:1/1.0")
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	_, err = c.GetRecords(context.Background())
	assertCode(t, err, managerapi.CodeProviderError)
}
