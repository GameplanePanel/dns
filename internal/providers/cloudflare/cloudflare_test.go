package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Proposed test file. It is NOT in the repository. It replays Cloudflare's v4
// documented response envelope ({"success","result","result_info","errors"})
// from an in-memory fake, and redirects the library's hard-coded
// https://api.cloudflare.com/client/v4 base to an httptest server through the
// unexported httpClient field.

const testZone = "example.com"

// rewriteTo sends every request the library makes to the test server.
type rewriteTo struct{ target *url.URL }

func (r rewriteTo) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = r.target.Scheme
	clone.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

type fakeRec struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
}

// fakeCF is a small Cloudflare DNS API: list (with type, name, content filters),
// create, patch and delete for one zone.
type fakeCF struct {
	mu      sync.Mutex
	nextID  int
	recs    []fakeRec
	created []string // "TYPE name" of each record created, in request order
	zoneNil bool     // zone lookup returns no zone
	status  int      // when non-zero, every request answers this status
	code    int      // Cloudflare error code in the failure body
	retry   string   // Retry-After header on failures
	txtFail bool     // list requests filtered by type=TXT answer 429
}

func fail(w http.ResponseWriter, status int, code int, retry string) {
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false,
		"errors":  []map[string]any{{"code": code, "message": "failure"}},
	})
}

func (f *fakeCF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		fail(w, f.status, f.code, f.retry)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/client/v4/zones" && r.Method == http.MethodGet:
		result := []map[string]any{{"id": "z1", "name": testZone}}
		if f.zoneNil {
			result = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	case strings.HasPrefix(r.URL.Path, "/client/v4/zones/z1/dns_records"):
		f.records(w, r)
	default:
		fail(w, http.StatusNotFound, 7003, "")
	}
}

func (f *fakeCF) records(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/client/v4/zones/z1/dns_records")
	id = strings.TrimPrefix(id, "/")
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		if f.txtFail && q.Get("type") == "TXT" {
			fail(w, http.StatusTooManyRequests, 10000, "7")
			return
		}
		var out []fakeRec
		for _, rec := range f.recs {
			if t := q.Get("type"); t != "" && rec.Type != t {
				continue
			}
			if n := q.Get("name"); n != "" && rec.Name != n {
				continue
			}
			if c := q.Get("content.exact"); c != "" && rec.Content != c {
				continue
			}
			if c := q.Get("content.contains"); c != "" && !strings.Contains(rec.Content, c) {
				continue
			}
			out = append(out, rec)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"result":  out,
			"result_info": map[string]any{
				"page": 1, "per_page": 100, "count": len(out), "total_count": len(out),
			},
		})
	case http.MethodPost:
		var in fakeRec
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.nextID++
		in.ID = "r" + strconv.Itoa(f.nextID)
		in.Name = absolute(in.Name)
		f.recs = append(f.recs, in)
		f.created = append(f.created, in.Type+" "+in.Name)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": in})
	case http.MethodDelete:
		for i, rec := range f.recs {
			if rec.ID == id {
				f.recs = append(f.recs[:i], f.recs[i+1:]...)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": rec})
				return
			}
		}
		fail(w, http.StatusNotFound, 81044, "")
	default:
		fail(w, http.StatusMethodNotAllowed, 405, "")
	}
}

func absolute(name string) string {
	if name == "@" || name == "" {
		return testZone
	}
	if strings.HasSuffix(name, "."+testZone) || name == testZone {
		return name
	}
	return name + "." + testZone
}

func newTestClient(t *testing.T, f *fakeCF) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(testZone, map[string][]byte{KeyAPIToken: []byte("test-token")})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient = &http.Client{Transport: rewriteTo{target: u}}
	return c
}

func managerCode(t *testing.T, err error) *managerapi.Error {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) {
		t.Fatalf("error %v is not a *managerapi.Error", err)
	}
	return me
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	if _, err := New("", map[string][]byte{KeyAPIToken: []byte("x")}); err == nil {
		t.Fatal("empty origin accepted")
	}
	_, err := New(testZone, map[string][]byte{})
	me := managerCode(t, err)
	if me.Code != managerapi.CodeCredentialsRejected {
		t.Fatalf("missing token: code %q", me.Code)
	}
	if !strings.Contains(me.Message, KeyAPIToken) {
		t.Fatalf("message does not name the missing key: %q", me.Message)
	}
	_, err = New(testZone, map[string][]byte{KeyAPIToken: []byte("   ")})
	if err == nil {
		t.Fatal("blank token accepted")
	}
	if strings.Contains(err.Error(), "   ") {
		t.Fatal("error echoes the value")
	}
	c, err := New("Example.COM.", map[string][]byte{KeyAPIToken: []byte(" tok \n")})
	if err != nil {
		t.Fatal(err)
	}
	if c.Origin() != testZone {
		t.Fatalf("origin %q", c.Origin())
	}
}

func TestPutGetDelete(t *testing.T) {
	t.Parallel()
	f := &fakeCF{}
	c := newTestClient(t, f)
	ctx := context.Background()

	// A multi-value set is created in one put.
	put := []managerapi.Record{{Name: "api.example.com", Type: "A", TTL: 300, Values: []string{"10.0.0.1", "10.0.0.2"}}}
	if err := c.PutRecords(ctx, put); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got) != 1 || got[0].Name != "api.example.com" || got[0].Type != "A" || got[0].TTL != 300 || len(got[0].Values) != 2 {
		t.Fatalf("get after put: %+v", got)
	}

	// A second put replaces the set with one value.
	put[0].Values = []string{"10.0.0.9"}
	if err := c.PutRecords(ctx, put); err != nil {
		t.Fatalf("second put: %v", err)
	}
	got, _ = c.GetRecords(ctx)
	if len(got) != 1 || len(got[0].Values) != 1 || got[0].Values[0] != "10.0.0.9" {
		t.Fatalf("set not replaced: %+v", got)
	}

	// Deleting one value keeps the rest; deleting without values removes the set.
	if err := c.DeleteRecords(ctx, []managerapi.Record{{Name: "api.example.com", Type: "A", Values: []string{"10.0.0.8"}}}); err != nil {
		t.Fatalf("delete absent value: %v", err)
	}
	got, _ = c.GetRecords(ctx)
	if len(got) != 1 {
		t.Fatalf("absent value removed something: %+v", got)
	}
	if err := c.DeleteRecords(ctx, []managerapi.Record{{Name: "api.example.com", Type: "A"}}); err != nil {
		t.Fatalf("delete set: %v", err)
	}
	got, _ = c.GetRecords(ctx)
	if len(got) != 0 {
		t.Fatalf("set not deleted: %+v", got)
	}
}

func TestPutRejectsEmptyAndDuplicateSets(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, &fakeCF{})
	ctx := context.Background()
	if err := c.PutRecords(ctx, []managerapi.Record{{Name: "a.example.com", Type: "A"}}); err == nil {
		t.Fatal("record without values accepted")
	}
	dup := []managerapi.Record{
		{Name: "a.example.com", Type: "A", Values: []string{"10.0.0.1"}},
		{Name: "a.example.com", Type: "A", Values: []string{"10.0.0.2"}},
	}
	if err := c.PutRecords(ctx, dup); err == nil {
		t.Fatal("duplicate set accepted")
	}
}

func TestPutInvalidValueIsInvalidRequest(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, &fakeCF{})
	err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "a.example.com", Type: "A", TTL: 60, Values: []string{"not-an-ip"}}})
	me := managerCode(t, err)
	if me.Code != managerapi.CodeInvalidRequest {
		t.Fatalf("code %q", me.Code)
	}
}

func TestRecordNameMustBeInZone(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, &fakeCF{})
	ctx := context.Background()
	// A suffix match without the dot boundary is not in the zone.
	err := c.PutRecords(ctx, []managerapi.Record{{Name: "myexample.com", Type: "A", TTL: 60, Values: []string{"10.0.0.1"}}})
	me := managerCode(t, err)
	if me.Code != managerapi.CodeInvalidRequest {
		t.Fatalf("code %q", me.Code)
	}
	// Case and a trailing dot do not change the zone match.
	inZone := []managerapi.Record{{Name: "WWW.Example.com.", Type: "A", TTL: 60, Values: []string{"10.0.0.1"}}}
	if err := c.PutRecords(ctx, inZone); err != nil {
		t.Fatalf("in-zone name refused: %v", err)
	}
}

func TestTTLClamp(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, &fakeCF{})
	ctx := context.Background()
	// 0 becomes 1 (Cloudflare automatic), 30 is raised to 60, 100000 is capped at 86400.
	cases := []struct {
		in   int
		want int
	}{
		{in: 0, want: 1},
		{in: 30, want: 60},
		{in: 100000, want: 86400},
	}
	for i, tc := range cases {
		name := "ttl" + strconv.Itoa(i) + ".example.com"
		put := []managerapi.Record{{Name: name, Type: "A", TTL: tc.in, Values: []string{"10.0.0.1"}}}
		if err := c.PutRecords(ctx, put); err != nil {
			t.Fatalf("put TTL %d: %v", tc.in, err)
		}
	}
	got, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	stored := map[string]int{}
	for _, r := range got {
		stored[r.Name] = r.TTL
	}
	for i, tc := range cases {
		name := "ttl" + strconv.Itoa(i) + ".example.com"
		if stored[name] != tc.want {
			t.Fatalf("TTL %d stored as %d, want %d", tc.in, stored[name], tc.want)
		}
	}
}

func TestValueDeleteIgnoresTrailingDot(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, &fakeCF{})
	ctx := context.Background()
	// Stored with the dot and deleted without it, then stored without and deleted with it.
	cases := []struct {
		stored string
		named  string
	}{
		{stored: "target.example.net.", named: "target.example.net"},
		{stored: "target.example.net", named: "target.example.net."},
	}
	for i, tc := range cases {
		name := "www" + strconv.Itoa(i) + ".example.com"
		put := []managerapi.Record{{Name: name, Type: "CNAME", TTL: 300, Values: []string{tc.stored}}}
		if err := c.PutRecords(ctx, put); err != nil {
			t.Fatalf("put: %v", err)
		}
		del := []managerapi.Record{{Name: name, Type: "CNAME", Values: []string{tc.named}}}
		if err := c.DeleteRecords(ctx, del); err != nil {
			t.Fatalf("delete: %v", err)
		}
		got, err := c.GetRecords(ctx)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		for _, r := range got {
			if r.Name == name {
				t.Fatalf("%s %s survived a value delete of %q: %+v", name, r.Type, tc.named, r)
			}
		}
	}
}

func TestMarkerWrittenFirst(t *testing.T) {
	t.Parallel()
	f := &fakeCF{}
	c := newTestClient(t, f)
	// The caller lists the record before its ownership marker.
	put := []managerapi.Record{
		{Name: "game.example.com", Type: "CNAME", TTL: 300, Values: []string{"node.example.net"}},
		{Name: "_owner.game.example.com", Type: "TXT", TTL: 300, Values: []string{`"owner=gp"`}},
	}
	if err := c.PutRecords(context.Background(), put); err != nil {
		t.Fatalf("put: %v", err)
	}
	f.mu.Lock()
	created := strings.Join(f.created, "|")
	f.mu.Unlock()
	want := "TXT _owner.game.example.com|CNAME game.example.com"
	if created != want {
		t.Fatalf("creation order %q, want %q", created, want)
	}
}

func TestTXTDeleteSurfacesSwallowedError(t *testing.T) {
	t.Parallel()
	// The library returns no error when a TXT lookup fails; the client must
	// still report the 429 it saw.
	f := &fakeCF{recs: []fakeRec{{ID: "t1", Type: "TXT", Name: "_marker.example.com", Content: `"owner"`, TTL: 60}}, txtFail: true}
	c := newTestClient(t, f)
	err := c.DeleteRecords(context.Background(), []managerapi.Record{{Name: "_marker.example.com", Type: "TXT", Values: []string{"owner"}}})
	me := managerCode(t, err)
	if me.Code != managerapi.CodeRateLimited || me.RetryAfterSeconds != 7 {
		t.Fatalf("got %+v", me)
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		status    int
		code      int
		retry     string
		zoneNil   bool
		want      string
		wantRetry int
	}{
		{name: "401 rejected", status: 401, code: 1000, want: managerapi.CodeCredentialsRejected},
		{name: "403 invalid token code", status: 403, code: 10000, want: managerapi.CodeCredentialsRejected},
		{name: "403 no permission", status: 403, code: 9109, want: managerapi.CodeNoWritePermission},
		{name: "404 zone", status: 404, code: 7003, want: managerapi.CodeZoneNotFound},
		{name: "429 with retry", status: 429, code: 10000, retry: "30", want: managerapi.CodeRateLimited, wantRetry: 30},
		{name: "429 bad retry", status: 429, code: 10000, retry: "soon", want: managerapi.CodeRateLimited, wantRetry: 0},
		{name: "500 provider", status: 500, code: 1, want: managerapi.CodeProviderError},
		{name: "zone lookup empty", zoneNil: true, want: managerapi.CodeZoneNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeCF{status: tc.status, code: tc.code, retry: tc.retry, zoneNil: tc.zoneNil}
			c := newTestClient(t, f)
			_, err := c.GetRecords(context.Background())
			me := managerCode(t, err)
			if me.Code != tc.want {
				t.Fatalf("code %q, want %q", me.Code, tc.want)
			}
			if me.RetryAfterSeconds != tc.wantRetry {
				t.Fatalf("retry %d, want %d", me.RetryAfterSeconds, tc.wantRetry)
			}
			if strings.Contains(me.Message, "test-token") {
				t.Fatal("message echoes the token")
			}
		})
	}
}
