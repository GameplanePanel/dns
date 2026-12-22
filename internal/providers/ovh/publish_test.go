package ovh

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/libdns/libdns"
	goovh "github.com/ovh/go-ovh/ovh"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const (
	markerSub   = "_gameplane-owner.mc"
	markerValue = "v=1;cluster=c;ref=games/mc;type=A"
)

// writeOVH adds to fakeOVH the record update call and a log of the writes, in
// the order the server received them. failTarget makes the creation of the
// record with that target fail.
type writeOVH struct {
	*fakeOVH
	failTarget string
	writes     []string
	putBodies  []string
}

func (f *writeOVH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad body"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if f.logWrite(w, r, body) {
		return
	}
	f.fakeOVH.ServeHTTP(w, r)
}

// logWrite records a write and reports whether it has answered the request.
func (f *writeOVH) logWrite(w http.ResponseWriter, r *http.Request, body []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		var rec wireRecord
		if r.URL.Path != recordURL || json.Unmarshal(body, &rec) != nil {
			return false
		}
		if f.failTarget != "" && rec.Target == f.failTarget {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "slow down"})
			return true
		}
		f.writes = append(f.writes, "create "+rec.FieldType+" "+rec.SubDomain)
	case http.MethodDelete:
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, recordURL+"/"), 10, 64)
		f.writes = append(f.writes, "delete "+f.recs[id].FieldType+" "+f.recs[id].SubDomain)
	case http.MethodPut:
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, recordURL+"/"), 10, 64)
		rec, ok := f.recs[id]
		if !ok || json.Unmarshal(body, &rec) != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return true
		}
		f.recs[id] = rec
		f.writes = append(f.writes, "update "+rec.FieldType+" "+rec.SubDomain)
		f.putBodies = append(f.putBodies, string(body))
		w.WriteHeader(http.StatusOK)
		return true
	}
	return false
}

// written returns the log of the writes so far.
func (f *writeOVH) written() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func newWriteClient(t *testing.T) (*writeOVH, *Client) {
	t.Helper()
	f := &writeOVH{fakeOVH: &fakeOVH{recs: map[int64]wireRecord{}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := newClient(testZone, validCreds(), srv.URL+"/1.0")
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	return f, c
}

// recordAndMarker is a put as the adapter sends it: the record, then its marker.
func recordAndMarker(ttl int, values ...string) []managerapi.Record {
	return []managerapi.Record{
		{Name: "mc.example.com", Type: "A", TTL: ttl, Values: values},
		{Name: markerSub + ".example.com", Type: "TXT", TTL: ttl, Values: []string{markerValue}},
	}
}

// An SRV value reads back in the form it was put in, with or without the
// trailing dot at OVH, so the hub sees it as published.
func TestSRVReadsBackInProtocolForm(t *testing.T) {
	const name, want = "_minecraft._tcp.mc.example.com", "0 0 31234 mc.example.com."
	f, c := newWriteClient(t)
	if err := c.PutRecords(t.Context(), []managerapi.Record{{Name: name, Type: "SRV", TTL: 300, Values: []string{want}}}); err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	f.seed(wireRecord{FieldType: "SRV", SubDomain: "_other._tcp", TTL: 300, Target: want})
	recs, err := c.GetRecords(t.Context())
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("GetRecords = %+v, want two SRV sets", recs)
	}
	for _, r := range recs {
		if !reflect.DeepEqual(r.Values, []string{want}) {
			t.Errorf("%s values = %q, want %q", r.Name, r.Values, want)
		}
	}
}

func TestMarkerIsWrittenBeforeRecord(t *testing.T) {
	f, c := newWriteClient(t)
	if err := c.PutRecords(t.Context(), recordAndMarker(300, "10.0.0.1")); err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	want := []string{"create TXT " + markerSub, "create A mc"}
	if got := f.written(); !reflect.DeepEqual(got, want) {
		t.Fatalf("writes = %q, want %q", got, want)
	}
}

// The library removes what it added when a later value fails. The marker is
// not part of that rollback, so no record can outlive it.
func TestMarkerSurvivesRecordRollback(t *testing.T) {
	f, c := newWriteClient(t)
	f.failTarget = "10.0.0.2"
	err := c.PutRecords(t.Context(), recordAndMarker(300, "10.0.0.1", "10.0.0.2"))
	assertCode(t, err, managerapi.CodeRateLimited)
	want := []string{"create TXT " + markerSub, "create A mc", "delete A mc"}
	if got := f.written(); !reflect.DeepEqual(got, want) {
		t.Fatalf("writes = %q, want %q", got, want)
	}
}

// A put that changes only the TTL updates the stored records and publishes
// the zone. A second put finds nothing to change.
func TestTTLChangeIsApplied(t *testing.T) {
	f, c := newWriteClient(t)
	f.seed(
		wireRecord{FieldType: "A", SubDomain: "mc", TTL: 300, Target: "10.0.0.1"},
		wireRecord{FieldType: "TXT", SubDomain: markerSub, TTL: 300, Target: `"` + markerValue + `"`},
		wireRecord{FieldType: "A", SubDomain: "www", TTL: 300, Target: "10.0.0.9"},
	)
	put := recordAndMarker(600, "10.0.0.1")
	if err := c.PutRecords(t.Context(), put); err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if got := f.refreshCount(); got != 1 {
		t.Errorf("refreshes = %d, want 1", got)
	}
	recs, err := c.GetRecords(t.Context())
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	ttls := map[string]int{}
	for _, r := range recs {
		ttls[r.Name] = r.TTL
	}
	want := map[string]int{"mc.example.com": 600, markerSub + ".example.com": 600, "www.example.com": 300}
	if !reflect.DeepEqual(ttls, want) {
		t.Errorf("TTLs = %v, want %v", ttls, want)
	}

	if err := c.PutRecords(t.Context(), put); err != nil {
		t.Fatalf("second PutRecords: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []string{`{"ttl":600}`, `{"ttl":600}`}; !reflect.DeepEqual(f.putBodies, want) {
		t.Errorf("update bodies = %q, want %q", f.putBodies, want)
	}
}

// A set that keeps one value and gains another ends with one TTL, and a TTL
// below OVH's minimum is not updated again and again.
func TestTTLOfKeptValueAndMinimum(t *testing.T) {
	f, c := newWriteClient(t)
	f.seed(wireRecord{FieldType: "A", SubDomain: "", TTL: 300, Target: "10.0.0.1"})
	put := []managerapi.Record{{Name: testZone, Type: "A", TTL: 30, Values: []string{"10.0.0.1", "10.0.0.2"}}}
	for range 2 {
		if err := c.PutRecords(t.Context(), put); err != nil {
			t.Fatalf("PutRecords: %v", err)
		}
	}
	if got, want := f.written(), []string{"create A ", "update A "}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range f.recs {
		if rec.TTL != minTTL {
			t.Errorf("record %+v, want TTL %d", rec, minTTL)
		}
	}
}

// partialStore stores the first set of records and refuses every later one.
type partialStore struct {
	captureStore
	calls int
}

func (s *partialStore) SetRecords(_ context.Context, _ string, recs []libdns.Record) ([]libdns.Record, error) {
	s.calls++
	if s.calls > 1 {
		return nil, &goovh.APIError{Code: http.StatusForbidden}
	}
	return recs, nil
}

// failingRefresh is a zoneRecorder whose refresh answers postErr.
type failingRefresh struct {
	zoneRecorder
	postErr error
}

func (z *failingRefresh) PostWithContext(ctx context.Context, url string, reqBody, resType interface{}) error {
	if err := z.zoneRecorder.PostWithContext(ctx, url, reqBody, resType); err != nil {
		return err
	}
	return z.postErr
}

// A put that fails part-way still publishes what it stored, and reports the
// code of the failed write even when the refresh fails too.
func TestPartlyFailedPutPublishesZone(t *testing.T) {
	cases := []struct {
		name    string
		postErr error
	}{
		{"refresh works", nil},
		{"refresh fails too", &goovh.APIError{Code: http.StatusTooManyRequests}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zr := &failingRefresh{postErr: tc.postErr}
			c := &Client{origin: testZone, api: &partialStore{}, zone: zr}
			err := c.PutRecords(t.Context(), recordAndMarker(300, "10.0.0.1"))
			assertCode(t, err, managerapi.CodeNoWritePermission)
			if want := []string{zoneURL(testZone) + "/refresh"}; !sameValues(zr.posts, want) {
				t.Errorf("zone refresh posts = %v, want one", zr.posts)
			}
		})
	}
}
