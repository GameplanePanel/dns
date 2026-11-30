package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

type call struct {
	method, path, query string
	body                string
}

type fake struct {
	mu    sync.Mutex
	calls []call
	h     func(w http.ResponseWriter, r *http.Request, body string)
}

func newClient(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body string)) (*Client, *fake) {
	t.Helper()
	f := &fake{h: h}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		b := make([]byte, 4096)
		for {
			n, err := r.Body.Read(b)
			buf.Write(b[:n])
			if err != nil {
				break
			}
		}
		if got := r.Header.Get("Authorization"); got != "Bearer s3cr3t-9f2" {
			t.Errorf("Authorization = %q", got)
		}
		f.mu.Lock()
		f.calls = append(f.calls, call{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, buf.String()})
		f.mu.Unlock()
		f.h(w, r, buf.String())
	}))
	t.Cleanup(srv.Close)
	c, err := New("Example.com.", map[string][]byte{KeyAPIToken: []byte(" s3cr3t-9f2 ")})
	if err != nil {
		t.Fatal(err)
	}
	c.baseURL = srv.URL
	c.httpClient = srv.Client()
	c.pollInterval = time.Millisecond
	return c, f
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func action(status string) map[string]any {
	return map[string]any{"action": map[string]any{"id": 7, "status": status, "command": "x"}}
}

func apiErr(code string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": "text that must not leak"}}
}

func wantCode(t *testing.T, err error, code string) *managerapi.Error {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
	if strings.Contains(me.Message, "leak") || strings.Contains(me.Message, "s3cr3t-9f2") {
		t.Fatalf("message leaks provider text: %q", me.Message)
	}
	return me
}

func TestNewValidation(t *testing.T) {
	if _, err := New("", map[string][]byte{KeyAPIToken: []byte("x")}); err == nil {
		t.Fatal("empty origin accepted")
	}
	_, err := New("example.com", map[string][]byte{KeyAPIToken: []byte("  ")})
	me := wantCode(t, err, managerapi.CodeCredentialsRejected)
	if !strings.Contains(me.Message, KeyAPIToken) {
		t.Fatalf("message does not name the key: %q", me.Message)
	}
	c, err := New("Example.COM.", map[string][]byte{KeyAPIToken: []byte("secret")})
	if err != nil {
		t.Fatal(err)
	}
	if c.Origin() != "example.com" {
		t.Fatalf("origin = %q", c.Origin())
	}
}

func TestGetRecordsPagesAndNames(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.URL.Query().Get("page") == "1" {
			writeJSON(w, 200, map[string]any{
				"rrsets": []map[string]any{
					{"name": "@", "type": "A", "ttl": 300, "records": []map[string]string{{"value": "1.2.3.4"}, {"value": "1.2.3.5"}}},
					{"name": "www", "type": "TXT", "ttl": nil, "records": []map[string]string{{"value": `"v=spf1 " "-all"`}}},
				},
				"meta": map[string]any{"pagination": map[string]any{"page": 1, "next_page": 2}},
			})
			return
		}
		writeJSON(w, 200, map[string]any{
			"rrsets": []map[string]any{{"name": "mc", "type": "SRV", "ttl": 60, "records": []map[string]string{{"value": "0 5 25565 mc.example.com."}}}},
			"meta":   map[string]any{"pagination": map[string]any{"page": 2, "next_page": nil}},
		})
	})
	got, err := c.GetRecords(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d sets: %+v", len(got), got)
	}
	if got[0].Name != "example.com" || got[0].Type != "A" || got[0].TTL != 300 || len(got[0].Values) != 2 {
		t.Fatalf("apex = %+v", got[0])
	}
	if got[1].Name != "www.example.com" || got[1].TTL != 0 || got[1].Values[0] != "v=spf1 -all" {
		t.Fatalf("txt = %+v", got[1])
	}
	if got[2].Name != "mc.example.com" || got[2].Type != "SRV" {
		t.Fatalf("srv = %+v", got[2])
	}
	if len(f.calls) != 2 || f.calls[0].path != "/zones/example.com/rrsets" || !strings.Contains(f.calls[0].query, "per_page=50") {
		t.Fatalf("calls = %+v", f.calls)
	}
}

func TestPutCreatesWithQuotedTXT(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, 201, map[string]any{"rrset": map[string]any{"id": "x/TXT"}, "action": map[string]any{"id": 7, "status": "success"}})
	})
	err := c.PutRecords(context.Background(), []managerapi.Record{
		{Name: "_gameplane.www.example.com", Type: "txt", TTL: 30, Values: []string{`say "hi"`}},
		{Name: "example.com", Type: "A", Values: []string{"1.2.3.4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || f.calls[0].method != http.MethodPost || f.calls[0].path != "/zones/example.com/rrsets" {
		t.Fatalf("calls = %+v", f.calls)
	}
	// PutRecords writes last-to-first, so the ownership marker (apex A, listed
	// second) is created before the TXT record it guards.
	var apex, txt struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		TTL     *int   `json:"ttl"`
		Records []struct {
			Value string `json:"value"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(f.calls[0].body), &apex); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(f.calls[1].body), &txt); err != nil {
		t.Fatal(err)
	}
	if apex.Name != "@" || apex.Type != "A" || apex.TTL != nil || apex.Records[0].Value != "1.2.3.4" {
		t.Fatalf("apex marker = %+v", apex)
	}
	if txt.Name != "_gameplane.www" || txt.Type != "TXT" || txt.TTL == nil || *txt.TTL != 60 || txt.Records[0].Value != `"say \"hi\""` {
		t.Fatalf("txt = %+v", txt)
	}
}

// Ownership marker first: a record is never written without its marker in place.
func TestPutWritesOwnershipMarkerFirst(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, 201, action("success"))
	})
	err := c.PutRecords(context.Background(), []managerapi.Record{
		{Name: "www.example.com", Type: "A", Values: []string{"9.9.9.9"}},
		{Name: "example.com", Type: "TXT", Values: []string{"marker"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("calls = %+v", f.calls)
	}
	if !strings.Contains(f.calls[0].body, `"name":"@"`) || !strings.Contains(f.calls[0].body, `"type":"TXT"`) {
		t.Fatalf("first write is not the marker: %s", f.calls[0].body)
	}
	if !strings.Contains(f.calls[1].body, `"name":"www"`) {
		t.Fatalf("second write is not the record: %s", f.calls[1].body)
	}
}

// A record with no TTL must not send a "ttl" key at all.
func TestPutOmitsZeroTTLKey(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, 201, action("success"))
	})
	if err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "example.com", Type: "A", Values: []string{"1.2.3.4"}}}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %+v", f.calls)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(f.calls[0].body), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["ttl"]; ok {
		t.Fatalf("zero TTL sent in body: %s", f.calls[0].body)
	}
}

func TestPutReplacesExistingSet(t *testing.T) {
	polls := 0
	c, f := newClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/zones/example.com/rrsets":
			writeJSON(w, 409, apiErr("uniqueness_error"))
		case strings.HasSuffix(r.URL.Path, "/actions/set_records"):
			writeJSON(w, 201, action("running"))
		case r.URL.Path == "/actions/7":
			polls++
			st := "running"
			if polls > 1 {
				st = "success"
			}
			writeJSON(w, 200, action(st))
		case strings.HasSuffix(r.URL.Path, "/actions/change_ttl"):
			writeJSON(w, 201, action("success"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "www.example.com", Type: "A", TTL: 120, Values: []string{"9.9.9.9"}}})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 2 {
		t.Fatalf("polls = %d", polls)
	}
	last := f.calls[len(f.calls)-1]
	if last.path != "/zones/example.com/rrsets/www/A/actions/change_ttl" || !strings.Contains(last.body, `"ttl":120`) {
		t.Fatalf("last = %+v", last)
	}
}

func TestPutRejectsEmptyValues(t *testing.T) {
	c, f := newClient(t, func(http.ResponseWriter, *http.Request, string) {})
	if err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "a.example.com", Type: "A"}}); err == nil {
		t.Fatal("expected error")
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls = %+v", f.calls)
	}
}

func TestActionFailureMapsToProviderError(t *testing.T) {
	c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, 201, map[string]any{"rrset": map[string]any{}, "action": map[string]any{"id": 7, "status": "error", "error": map[string]string{"code": "x", "message": "leak"}}})
	})
	err := c.PutRecords(context.Background(), []managerapi.Record{{Name: "a.example.com", Type: "A", Values: []string{"1.1.1.1"}}})
	wantCode(t, err, managerapi.CodeProviderError)
}

func TestDeleteWholeSetAndValues(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, 201, action("success"))
	})
	err := c.DeleteRecords(context.Background(), []managerapi.Record{
		{Name: "www.example.com", Type: "A"},
		{Name: "example.com", Type: "TXT", Values: []string{"hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls[0].method != http.MethodDelete || f.calls[0].path != "/zones/example.com/rrsets/www/A" {
		t.Fatalf("call0 = %+v", f.calls[0])
	}
	if f.calls[1].method != http.MethodPost || f.calls[1].path != "/zones/example.com/rrsets/@/TXT/actions/remove_records" ||
		!strings.Contains(f.calls[1].body, `"value":"\"hello\""`) {
		t.Fatalf("call1 = %+v", f.calls[1])
	}
}

func TestDeleteMissingSetIsOKButMissingZoneIsNot(t *testing.T) {
	zoneExists := true
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.URL.Path == "/zones/example.com" && zoneExists {
			writeJSON(w, 200, map[string]any{"zone": map[string]any{}})
			return
		}
		writeJSON(w, 404, apiErr("not_found"))
	})
	rec := []managerapi.Record{{Name: "gone.example.com", Type: "A"}}
	if err := c.DeleteRecords(context.Background(), rec); err != nil {
		t.Fatalf("missing set: %v", err)
	}
	zoneExists = false
	wantCode(t, c.DeleteRecords(context.Background(), rec), managerapi.CodeZoneNotFound)
}

func TestErrorMapping(t *testing.T) {
	reset := time.Now().Add(90 * time.Second).Unix()
	cases := []struct {
		name   string
		status int
		hdr    map[string]string
		code   string
		retry  int
	}{
		{"unauthorized", 401, nil, managerapi.CodeCredentialsRejected, 0},
		{"forbidden", 403, nil, managerapi.CodeNoWritePermission, 0},
		{"zone", 404, nil, managerapi.CodeZoneNotFound, 0},
		{"retry-after", 429, map[string]string{"Retry-After": "17"}, managerapi.CodeRateLimited, 17},
		{"reset", 429, map[string]string{"RateLimit-Reset": itoa(reset)}, managerapi.CodeRateLimited, -1},
		{"no-hint", 429, nil, managerapi.CodeRateLimited, 1},
		{"server", 500, nil, managerapi.CodeProviderError, 0},
		{"invalid", 422, nil, managerapi.CodeProviderError, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
				for k, v := range tc.hdr {
					w.Header().Set(k, v)
				}
				writeJSON(w, tc.status, apiErr("some_code"))
			})
			for _, run := range []func() error{
				func() error { _, err := c.GetRecords(context.Background()); return err },
				func() error {
					return c.PutRecords(context.Background(), []managerapi.Record{{Name: "a.example.com", Type: "A", Values: []string{"1.1.1.1"}}})
				},
			} {
				me := wantCode(t, run(), tc.code)
				switch {
				case tc.retry == -1:
					if me.RetryAfterSeconds < 85 || me.RetryAfterSeconds > 95 {
						t.Fatalf("retry = %d", me.RetryAfterSeconds)
					}
				case me.RetryAfterSeconds != tc.retry:
					t.Fatalf("retry = %d, want %d", me.RetryAfterSeconds, tc.retry)
				}
			}
		})
	}
}

func TestTransportErrorAndCancel(t *testing.T) {
	c, _ := newClient(t, func(_ http.ResponseWriter, _ *http.Request, _ string) {})
	c.baseURL = "http://127.0.0.1:1"
	_, err := c.GetRecords(context.Background())
	wantCode(t, err, managerapi.CodeProviderError)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.GetRecords(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestTXTQuoting(t *testing.T) {
	long := strings.Repeat("a", 300)
	q := quoteTXT(long)
	if strings.Count(q, `"`) != 4 {
		t.Fatalf("expected two chunks: %q", q)
	}
	if got := unquoteTXT(q); got != long {
		t.Fatal("round trip of long value failed")
	}
	for _, v := range []string{`plain`, `with "quotes" and \ slash`, ``, `"a" "b"`, `"open`, `"abc\"`} {
		if got := unquoteTXT(quoteTXT(v)); got != v {
			t.Fatalf("round trip %q -> %q", v, got)
		}
	}
	if quoteTXT(`"already"`) != `"already"` {
		t.Fatal("quoted value changed")
	}
	// A value with an unescaped inner quote is not one quoted string, so it is
	// escaped and quoted rather than passed through unchanged.
	if got := quoteTXT(`"a" "b"`); got != `"\"a\" \"b\""` {
		t.Fatalf("inner quotes not escaped: %q", got)
	}
	if got := quoteTXT(`"open`); got != `"\"open"` {
		t.Fatalf("unclosed quote not escaped: %q", got)
	}
	if got := quoteTXT(`"abc\"`); got != `"\"abc\\\""` {
		t.Fatalf("escaped closing quote not treated as open: %q", got)
	}
	if unquoteTXT(`unquoted`) != `unquoted` || unquoteTXT(`"open`) != `"open` || unquoteTXT(`"a" b`) != `"a" b` {
		t.Fatal("malformed values must pass through")
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
