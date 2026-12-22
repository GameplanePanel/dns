package cloudflare

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const markerName = "_gameplane-owner.game.example.com"

// markerListedFirst is a zone whose record list names the marker before its record.
func markerListedFirst() *fakeCF {
	return &fakeCF{nextID: 2, recs: []fakeRec{
		{ID: "r1", Type: "TXT", Name: markerName, Content: `"old-marker"`, TTL: 300},
		{ID: "r2", Type: "A", Name: "game.example.com", Content: "10.0.0.1", TTL: 300},
	}}
}

func replaceGame(t *testing.T, c *Client) error {
	t.Helper()
	return c.PutRecords(t.Context(), []managerapi.Record{
		{Name: "game.example.com", Type: "A", TTL: 300, Values: []string{"10.0.0.2"}},
		{Name: markerName, Type: "TXT", TTL: 300, Values: []string{"new-marker"}},
	})
}

func (f *fakeCF) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, rec := range f.recs {
		out = append(out, rec.Type+" "+rec.Name)
	}
	return out
}

// A failure on the second delete leaves the marker, never the record alone.
func TestPutDeletesRecordBeforeMarker(t *testing.T) {
	t.Parallel()
	f := markerListedFirst()
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && deletes.Add(1) > 1 {
			fail(w, http.StatusTooManyRequests, 10000, "7")
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestClient(t, f)
	c.httpClient = &http.Client{Transport: rewriteTo{target: u}}

	if me := managerCode(t, replaceGame(t, c)); me.Code != managerapi.CodeRateLimited {
		t.Fatalf("code %q, want rate_limited", me.Code)
	}
	if got, want := f.names(), []string{"TXT " + markerName}; !reflect.DeepEqual(got, want) {
		t.Fatalf("records left = %q, want %q", got, want)
	}
}

// The library hides a failed TXT lookup. The put stops there instead of
// writing a second marker next to the old one.
func TestPutStopsAtHiddenMarkerDeleteError(t *testing.T) {
	t.Parallel()
	f := markerListedFirst()
	f.txtFail = true
	c := newTestClient(t, f)
	if me := managerCode(t, replaceGame(t, c)); me.Code != managerapi.CodeRateLimited {
		t.Fatalf("code %q, want rate_limited", me.Code)
	}
	if got, want := f.names(), []string{"TXT " + markerName}; !reflect.DeepEqual(got, want) {
		t.Fatalf("records left = %q, want %q", got, want)
	}
}
