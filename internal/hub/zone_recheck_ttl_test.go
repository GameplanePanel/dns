package hub

import (
	"context"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A zone whose write test failed is tested again on the next reconcile, so it
// connects once the admin fixes the credentials, without a spec change.
func TestZoneFailedCheckRunsAgain(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.checkErr = &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "bad key"}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))

	res, err := h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile")
	if res.RequeueAfter <= 0 {
		t.Fatal("a failed check asked for no later retry")
	}
	if z := getZone(t, c, "example-com"); z.Status.State != crd.CredentialsRejected {
		t.Fatalf("state = %q, want CredentialsRejected", z.Status.State)
	}

	fm.checkErr = nil
	_, err = h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile after the fix")
	if fm.checks != 2 {
		t.Fatalf("checks = %d, want 2: the failed zone was not tested again", fm.checks)
	}
	if z := getZone(t, c, "example-com"); z.Status.State != crd.Connected {
		t.Fatalf("state after the fix = %q, want Connected", z.Status.State)
	}
}

// A game server's records take the default TTL of their zone; an admin record
// keeps its own TTL.
func TestRecordTTLFollowsZoneDefaultForServers(t *testing.T) {
	zone := providerZone("example-com", testZone)
	zone.Spec.DefaultTTL = 900
	rec := aRec("play.example.com", "203.0.113.7")

	if got := recordTTL(gameSet("mc", rec), zone, rec); got != 900 {
		t.Fatalf("server record TTL = %d, want the zone default 900", got)
	}
	if got := recordTTL(adminSet("admin-example-com", testZone, rec), zone, rec); got != 300 {
		t.Fatalf("admin record TTL = %d, want its own 300", got)
	}
	zone.Spec.DefaultTTL = 0
	if got := recordTTL(gameSet("mc", rec), zone, rec); got != 300 {
		t.Fatalf("server record TTL without a zone default = %d, want 300", got)
	}
}

// The zone default TTL reaches the provider when a server's record is published.
func TestPublishUsesZoneDefaultTTL(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	zone := providerZone("example-com", testZone)
	zone.Spec.DefaultTTL = 900
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, zone, set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	got, err := fm.Records(ctx, testZone, "play.example.com", "A")
	mustNoErr(t, err, "read record")
	if len(got.Records) != 1 || got.Records[0].TTL != 900 {
		t.Fatalf("records at provider = %+v, want one with TTL 900", got.Records)
	}
}
