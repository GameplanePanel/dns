package rfc2136

import (
	"errors"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A record name outside the zone is refused before any DNS message is sent:
// libdns.RelativeName would pass it through and the server would read it
// under the zone.
func TestNamesOutsideZoneAreRefusedBeforeSending(t *testing.T) {
	c, err := New(testOrigin, map[string][]byte{
		KeyServer:        []byte("127.0.0.1:1"),
		KeyTSIGName:      []byte(testKeyName),
		KeyTSIGAlgorithm: []byte("hmac-sha256"),
		KeyTSIGSecret:    []byte(testSecret),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	outside := managerapi.Record{Name: "play.example.org", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}
	for name, call := range map[string]func() error{
		"put":           func() error { return c.PutRecords(t.Context(), []managerapi.Record{outside}) },
		"delete values": func() error { return c.DeleteRecords(t.Context(), []managerapi.Record{outside}) },
		"delete set": func() error {
			return c.DeleteRecords(t.Context(), []managerapi.Record{{Name: outside.Name, Type: "A"}})
		},
	} {
		err := call()
		var me *managerapi.Error
		if !errors.As(err, &me) || me.Code != managerapi.CodeInvalidRequest {
			t.Errorf("%s: error = %v, want invalid_request", name, err)
		}
	}
}

func TestPutRecordsStillRejectsEmptyValues(t *testing.T) {
	c, err := New(testOrigin, map[string][]byte{
		KeyServer:        []byte("127.0.0.1:1"),
		KeyTSIGName:      []byte(testKeyName),
		KeyTSIGAlgorithm: []byte("hmac-sha256"),
		KeyTSIGSecret:    []byte(testSecret),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.PutRecords(t.Context(), []managerapi.Record{{Name: "www." + testOrigin, Type: "A"}}); err == nil {
		t.Fatal("PutRecords accepted a record without values")
	}
}
