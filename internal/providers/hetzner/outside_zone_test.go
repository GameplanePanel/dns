package hetzner

import (
	"errors"
	"net/http"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A record name outside the zone is refused before any API call, for writes
// and deletes alike: trimming nothing off it would write it under the zone.
func TestNamesOutsideZoneAreRefusedWithoutAPICall(t *testing.T) {
	c, f := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("the API was called for a name outside the zone")
		w.WriteHeader(http.StatusInternalServerError)
	})
	outside := managerapi.Record{Name: "play.example.org", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}
	for name, call := range map[string]func() error{
		"put": func() error { return c.PutRecords(t.Context(), []managerapi.Record{outside}) },
		"delete": func() error {
			return c.DeleteRecords(t.Context(), []managerapi.Record{{Name: outside.Name, Type: "A"}})
		},
	} {
		err := call()
		var me *managerapi.Error
		if !errors.As(err, &me) || me.Code != managerapi.CodeInvalidRequest {
			t.Errorf("%s: error = %v, want invalid_request", name, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 {
		t.Fatalf("API calls = %d, want none", len(f.calls))
	}
}

func TestRelativeNameInsideZone(t *testing.T) {
	c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusOK) })
	cases := map[string]string{
		"example.com":           "@",
		"Example.com.":          "@",
		"@":                     "@",
		"play.example.com":      "play",
		"_mc._tcp.Example.COM.": "_mc._tcp",
		"a.b.example.com":       "a.b",
	}
	for in, want := range cases {
		got, err := c.relativeName(in)
		if err != nil || got != want {
			t.Errorf("relativeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"example.org", "notexample.com", "play.example.com.evil.net"} {
		if _, err := c.relativeName(in); err == nil {
			t.Errorf("relativeName(%q) accepted a name outside the zone", in)
		}
	}
}
