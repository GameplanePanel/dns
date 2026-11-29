package managerapi

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRoundTripEveryCall(t *testing.T) {
	ctx := context.Background()
	c := newFakeServer(t, &fakeManager{})

	health, err := c.Health(ctx)
	if err != nil || health != (HealthResponse{Provider: "fake", Version: "1.2.3"}) {
		t.Fatalf("Health = %+v, %v", health, err)
	}

	check, err := c.CheckZone(ctx, "example.com")
	if err != nil || !check.OK {
		t.Fatalf("CheckZone = %+v, %v", check, err)
	}

	recs, err := c.Records(ctx, "example.com", "play.example.com", "A")
	wantRecs := []Record{{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"example.com"}}}
	if err != nil || !reflect.DeepEqual(recs.Records, wantRecs) {
		t.Fatalf("Records = %+v, %v", recs, err)
	}

	owned, err := c.Owned(ctx, "example.com", "cluster-a")
	if err != nil || len(owned.Records) != 1 || owned.Records[0].Values[0] != "cluster-a" ||
		owned.Markers[0] != "v=1;cluster=cluster-a;ref=games/mc;type=A" {
		t.Fatalf("Owned = %+v, %v", owned, err)
	}

	put := PutRecordRequest{
		Record: Record{Name: "_minecraft._tcp.play.example.com", Type: "SRV", TTL: 300,
			Values: []string{"0 0 31234 play.example.com."}},
		Marker: "v=1;cluster=cluster-a;ref=games/mc;type=SRV",
	}
	applied, err := c.PutRecord(ctx, "example.com", put)
	if err != nil || !reflect.DeepEqual(applied.Applied, put.Record) {
		t.Fatalf("PutRecord = %+v, %v", applied, err)
	}

	if err := c.DeleteRecord(ctx, "example.com", DeleteRecordRequest{
		Name: "play.example.com", Type: "A", Marker: "v=1;cluster=cluster-a;ref=games/mc;type=A",
	}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}

	hosted, err := c.PutHosted(ctx, "lan.example.net", HostedZone{
		Serial:  2026112703,
		SOA:     SOA{MName: "ns1.example.net", RName: "hostmaster.example.net", Refresh: 3600, Retry: 600, Expire: 1209600, Minimum: 300},
		NS:      []string{"ns1.example.net"},
		Records: []Record{{Name: "lan.example.net", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}},
	})
	if err != nil || hosted.Serial != 2026112703 {
		t.Fatalf("PutHosted = %+v, %v", hosted, err)
	}
}

func TestClientEscapesZoneSegment(t *testing.T) {
	c, err := NewClient("https://manager.example:8443/base", nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got := c.endpoint(nil, "v1", "zones", "a/b", "records")
	want := "https://manager.example:8443/base/v1/zones/a%2Fb/records"
	if got != want {
		t.Fatalf("endpoint = %q, want %q", got, want)
	}
}

func TestNewClientRejectsBadBaseURL(t *testing.T) {
	for _, in := range []string{"", "ftp://x", "https://", "://nope"} {
		if _, err := NewClient(in, nil); err == nil {
			t.Errorf("NewClient(%q) returned no error", in)
		}
	}
}

func TestEveryErrorCodeCrossesTheWire(t *testing.T) {
	codes := []string{
		CodeCredentialsRejected, CodeZoneNotFound, CodeNoWritePermission,
		CodeRateLimited, CodeNotOwned, CodeProviderError,
	}
	ctx := context.Background()
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			c := newFakeServer(t, &fakeManager{err: &Error{Code: code, Message: "boom"}})
			calls := map[string]func() error{
				"health": func() error { _, err := c.Health(ctx); return err },
				"check":  func() error { _, err := c.CheckZone(ctx, "z.example"); return err },
				"records": func() error {
					_, err := c.Records(ctx, "z.example", "n.z.example", "A")
					return err
				},
				"owned": func() error { _, err := c.Owned(ctx, "z.example", "cl"); return err },
				"put": func() error {
					_, err := c.PutRecord(ctx, "z.example", PutRecordRequest{Record: Record{Name: "n", Type: "A"}, Marker: "m"})
					return err
				},
				"delete": func() error {
					return c.DeleteRecord(ctx, "z.example", DeleteRecordRequest{Name: "n", Type: "A", Marker: "m"})
				},
				"hosted": func() error { _, err := c.PutHosted(ctx, "z.example", HostedZone{}); return err },
			}
			for name, call := range calls {
				err := call()
				var me *Error
				if !errors.As(err, &me) {
					t.Fatalf("%s: error %v is not *Error", name, err)
				}
				if me.Code != code || me.Message != "boom" {
					t.Fatalf("%s: got %+v, want code %s", name, me, code)
				}
			}
		})
	}
}

func TestRateLimitRetryAfterCarried(t *testing.T) {
	c := newFakeServer(t, &fakeManager{err: &Error{Code: CodeRateLimited, RetryAfterSeconds: 30}})
	_, err := c.Health(context.Background())
	var me *Error
	if !errors.As(err, &me) || me.RetryAfterSeconds != 30 {
		t.Fatalf("Health error = %v, want RetryAfterSeconds 30", err)
	}
}

func TestNonProtocolErrorBodyBecomesProviderError(t *testing.T) {
	// A non-*Error from the manager must not leak its text to the hub.
	c := newFakeServer(t, &fakeManager{err: errors.New("token abc123 rejected")})
	_, err := c.Health(context.Background())
	var me *Error
	if !errors.As(err, &me) || me.Code != CodeProviderError {
		t.Fatalf("Health error = %v, want provider_error", err)
	}
	if strings.Contains(me.Message, "abc123") {
		t.Fatalf("provider message leaked: %q", me.Message)
	}
}
