package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// countingOwnedManager counts Owned calls and can make them fail.
type countingOwnedManager struct {
	*fakeManager
	ownedErr   error
	ownedCalls int
}

func (m *countingOwnedManager) Owned(ctx context.Context, zone, cluster string) (managerapi.OwnedResponse, error) {
	m.ownedCalls++
	if m.ownedErr != nil {
		return managerapi.OwnedResponse{}, m.ownedErr
	}
	return m.fakeManager.Owned(ctx, zone, cluster)
}

// An owned count that cannot be read does not fail any reconcile, is not asked
// for again inside the count's backoff window, and is written after it.
func TestFailedOwnedCountDoesNotFailReconcilesAndIsRetried(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	limited := &countingOwnedManager{fakeManager: newFakeManager(), ownedErr: &managerapi.Error{
		Code: managerapi.CodeRateLimited, Message: "slow down", RetryAfterSeconds: 60,
	}}
	other := providerZone("other-example", "other.example")
	other.Spec.Provider = "ovh"
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": limited, "ovh": newFakeManager()},
		providerZone("example-com", testZone), other,
		gameSet("mc", aRec("play.example.com", "203.0.113.7")),
		gameSet("elsewhere", aRec("play.other.example", "203.0.113.8")))

	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile with a failing count")
	mustNoErr(t, reconcileErr(h, "games", "elsewhere"), "reconcile of a set in another zone")
	if limited.ownedCalls != 1 {
		t.Fatalf("owned counts inside the backoff window = %d, want 1", limited.ownedCalls)
	}
	if n := getZone(t, c, "other-example").Status.OwnedRecords; n != 1 {
		t.Fatalf("ownedRecords of the healthy zone = %d, want 1", n)
	}

	limited.ownedErr = nil
	clock.t = clock.t.Add(61 * time.Second)
	mustNoErr(t, h.refreshChangedZones(ctx), "refresh after the window")
	if n := getZone(t, c, "example-com").Status.OwnedRecords; n != 1 {
		t.Fatalf("ownedRecords after the retry = %d, want 1", n)
	}
	mustNoErr(t, h.refreshChangedZones(ctx), "refresh with nothing owed")
	if limited.ownedCalls != 2 {
		t.Fatalf("owned counts = %d, want 2: a refreshed zone was counted again", limited.ownedCalls)
	}
}

// A failed owned count does not hold back the zone's records: the set stays
// Published when it reconciles again, a change is still written, and the count
// is read once its own window has passed.
func TestFailedOwnedCountLeavesRecordsPublished(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	m := &countingOwnedManager{fakeManager: newFakeManager(), ownedErr: &managerapi.Error{
		Code: managerapi.CodeRateLimited, Message: "slow down", RetryAfterSeconds: 60,
	}}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": m},
		providerZone("example-com", testZone), gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	published := func(when string) {
		t.Helper()
		mustNoErr(t, reconcileErr(h, "games", "mc"), when)
		recs := getSet(t, c, "games", "mc").Status.Records
		if st := statusOf(recs, "play.example.com", "A"); st == nil || st.State != crd.RecordStatePublished {
			t.Fatalf("%s: records = %s, want Published", when, describe(recs))
		}
	}
	published("reconcile with a failing count")
	published("reconcile again inside the count window")

	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("play.example.com", "203.0.113.9")}
	mustNoErr(t, c.Update(ctx, cur), "change the address")
	published("change inside the count window")
	if got := m.values(testZone, "play.example.com", "A"); len(got) != 1 || got[0] != "203.0.113.9" {
		t.Fatalf("provider values = %v, want the changed address", got)
	}
	if m.ownedCalls != 1 {
		t.Fatalf("owned counts inside the window = %d, want 1", m.ownedCalls)
	}

	m.ownedErr = nil
	clock.t = clock.t.Add(61 * time.Second)
	published("reconcile after the count window")
	if n := getZone(t, c, "example-com").Status.OwnedRecords; n != 1 || m.ownedCalls != 2 {
		t.Fatalf("ownedRecords = %d after %d counts, want 1 after 2", n, m.ownedCalls)
	}
}

// Failures to list the zones or to write a zone status are still returned, and
// the zone stays marked for the next refresh.
func TestZoneRefreshReportsClusterFailures(t *testing.T) {
	cases := []struct {
		name  string
		fault func(*faultClient)
	}{
		{"list zones", func(f *faultClient) { f.listZoneErr = errFault }},
		{"zone status", func(f *faultClient) { f.statusZoneErr = errFault }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h, fc, c := newFaultHub(t, &testClock{t: base}, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
				providerZone("example-com", testZone))
			h.markChanged(testZone)
			tc.fault(fc)
			if err := h.refreshChangedZones(ctx); !errors.Is(err, errFault) {
				t.Fatalf("refresh error = %v, want the injected failure", err)
			}
			resetFaults(fc)
			mustNoErr(t, h.refreshChangedZones(ctx), "refresh after the fault")
			if getZone(t, c, "example-com").Status.LastSyncTime == nil {
				t.Fatal("the zone was not refreshed again after the failure")
			}
		})
	}
}

// Removing a zone drops its backoff, so one connected later under the same
// domain starts clean.
func TestRemovedZoneDropsItsBackoff(t *testing.T) {
	z := providerZone("example-com", testZone)
	z.Spec.Paused = true // nothing is withdrawn, so no call closes the backoff
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"rfc2136": newFakeManager()}, z)
	h.noteFailure(testZone, errTransport)
	h.noteFailure(countGate(testZone), errTransport)

	removeZone(t, h, c)
	for _, key := range []string{testZone, countGate(testZone)} {
		if _, blocked := h.blocked(key); blocked {
			t.Fatalf("the backoff %q of a removed zone was kept", key)
		}
	}
}
