package hub

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A missing set is ignored; each read of the set or its zones reports its failure.
func TestReconcileRecordSetReportsReadFailures(t *testing.T) {
	clock := &testClock{t: base}
	h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		providerZone("example-com", testZone),
		gameSet("mc", aRec("play.example.com", "203.0.113.7")))

	res, err := h.ReconcileRecordSet(t.Context(), keyFor("games", "missing"))
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("missing set: result %+v, err %v", res, err)
	}

	cases := []struct {
		name  string
		fault func(*faultClient)
	}{
		{"get", func(f *faultClient) { f.getSetErr = errFault }},
		{"list zones", func(f *faultClient) { f.listZoneErr = errFault }},
		{"list sets", func(f *faultClient) { f.listSetErr = errFault }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetFaults(fc)
			tc.fault(fc)
			if _, err := h.ReconcileRecordSet(t.Context(), keyFor("games", "mc")); !errors.Is(err, errFault) {
				t.Fatalf("reconcile error = %v, want the injected failure", err)
			}
		})
	}
}

func TestReconcileRecordSetReportsFinalizerWriteFailure(t *testing.T) {
	clock := &testClock{t: base}
	h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		providerZone("example-com", testZone),
		gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	fc.patchSetErr = errFault
	if _, err := h.ReconcileRecordSet(t.Context(), keyFor("games", "mc")); !errors.Is(err, errFault) {
		t.Fatalf("reconcile error = %v, want the injected failure", err)
	}
}

// Each record that cannot be published carries the reason for it.
func TestUnpublishableRecordsGetTheirReasons(t *testing.T) {
	clock := &testClock{t: base}
	fm := newFakeManager()
	ovh := providerZone("ovh-com", "ovh.example")
	ovh.Spec.Provider = "ovh"
	paused := providerZone("paused-com", "paused.example")
	paused.Spec.Paused = true
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), ovh, paused,
		adminSet("admin-www", testZone, aRec("www.example.com", "198.51.100.9")),
		gameSet("nozone", aRec("host.other.org", "192.0.2.1")),
		gameSet("nomgr", aRec("svc.ovh.example", "192.0.2.2")),
		gameSet("pausedset", aRec("x.paused.example", "192.0.2.3")))

	cases := []struct {
		ns, name, record, state, reason string
	}{
		{"games", "nozone", "host.other.org", crd.RecordStateNotPublished, "Not published: no connected zone for host.other.org"},
		{"games", "nomgr", "svc.ovh.example", crd.RecordStatePending, `Pending: no manager configured for "ovh"`},
		{"gameplane", "admin-www", "www.example.com", crd.RecordStateNotPublished, "Not published: Admin record sets are only valid for Hosted zones"},
		{"games", "pausedset", "x.paused.example", crd.RecordStatePending, "Pending: zone is paused"},
	}
	for _, tc := range cases {
		if _, err := h.ReconcileRecordSet(t.Context(), keyFor(tc.ns, tc.name)); err != nil {
			t.Fatalf("reconcile %s: %v", tc.name, err)
		}
		st := statusOf(getSet(t, c, tc.ns, tc.name).Status.Records, tc.record, "A")
		if st == nil || st.State != tc.state || st.Reason != tc.reason {
			t.Fatalf("%s: A = %+v, want %s %q", tc.name, st, tc.state, tc.reason)
		}
	}
}

// A withdrawal that fails stays listed as Pending and is retried later.
func TestRemovedRecordWithdrawalFailureStaysPendingUntilItWorks(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = nil
	mustNoErr(t, c.Update(ctx, cur), "drop record from spec")

	fm.setDown(true)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "withdraw while down")
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStatePending || !strings.HasPrefix(st.Reason, "Pending: withdrawal failed: ") {
		t.Fatalf("A while down = %+v, want Pending withdrawal failure", st)
	}

	fm.setDown(false)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "withdraw after recovery")
	if st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A"); st != nil {
		t.Fatalf("A after withdrawal = %+v, want it dropped", st)
	}
	if fm.has(testZone, "play.example.com", "A") {
		t.Fatal("withdrawn record still at the provider")
	}
}

// A removed record in a paused zone stays where it is, listed as Pending.
func TestRemovedRecordInPausedZoneIsKeptAndPending(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	zone := getZone(t, c, "example-com")
	zone.Spec.Paused = true
	mustNoErr(t, c.Update(ctx, zone), "pause zone")
	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = nil
	mustNoErr(t, c.Update(ctx, cur), "drop record from spec")

	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile with paused zone")
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStatePending || st.Reason != "Pending: zone is paused" {
		t.Fatalf("A = %+v, want Pending: zone is paused", st)
	}
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("paused zone lost its record")
	}
}

// A removed record whose zone has no configured manager fails the reconcile.
func TestRemovedRecordInZoneWithoutManagerFailsTheReconcile(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	ovh := providerZone("example-com", testZone)
	ovh.Spec.Provider = "ovh"
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()}, ovh, gameSet("mc"))
	mustNoErr(t, h.patchSetRecords(ctx, keyFor("games", "mc"), []crd.RecordStatus{
		{Name: "play.example.com", Type: "A", Zone: testZone, State: crd.RecordStatePublished},
	}), "seed old record status")

	if _, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc")); err == nil || !strings.Contains(err.Error(), `no manager configured for "ovh"`) {
		t.Fatalf("reconcile error = %v, want the missing manager", err)
	}
}

// A removed record whose zone no longer exists is dropped from the status.
func TestRemovedRecordWithoutZoneIsDropped(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		providerZone("example-com", testZone), gameSet("mc"))
	mustNoErr(t, h.patchSetRecords(ctx, keyFor("games", "mc"), []crd.RecordStatus{
		{Name: "x.gone.example", Type: "A", Zone: "gone.example", State: crd.RecordStatePublished},
	}), "seed old record status")

	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile")
	if n := len(getSet(t, c, "games", "mc").Status.Records); n != 0 {
		t.Fatalf("status records = %d, want 0", n)
	}
}

// deletingSet returns a GameServer set that carries the withdraw finalizer, so
// that deleting it leaves the object in place until the hub finalizes it.
func deletingSet(name string, records ...crd.RecordSpec) *crd.DNSRecordSet {
	rs := gameSet(name, records...)
	rs.Finalizers = []string{crd.WithdrawFinalizer}
	return rs
}

// A deleted set whose records have no live zone releases its finalizer.
func TestDeletedSetWithoutLiveZoneReleasesFinalizer(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, _, c := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		providerZone("example-com", testZone), deletingSet("mc", aRec("host.other.org", "192.0.2.1")))
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "finalize")

	var rs crd.DNSRecordSet
	if err := c.Get(ctx, keyFor("games", "mc"), &rs); !apierrors.IsNotFound(err) {
		t.Fatalf("set after finalize: err = %v, want NotFound", err)
	}
}

// A deleted set in a paused zone leaves the provider records alone.
func TestDeletedSetInPausedZoneLeavesRecordsAlone(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	zone := providerZone("example-com", testZone)
	zone.Spec.Paused = true
	h, _, c := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		zone, deletingSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "finalize")

	if _, deletes, _ := fm.counts(); deletes != 0 {
		t.Fatalf("paused zone got %d deletes, want 0", deletes)
	}
	var rs crd.DNSRecordSet
	if err := c.Get(ctx, keyFor("games", "mc"), &rs); !apierrors.IsNotFound(err) {
		t.Fatalf("set after finalize: err = %v, want NotFound", err)
	}
}

// A deleted set whose zone has no configured manager keeps its finalizer.
func TestDeletedSetWithoutManagerKeepsFinalizer(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	ovh := providerZone("example-com", testZone)
	ovh.Spec.Provider = "ovh"
	h, _, c := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		ovh, deletingSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")

	if err := reconcileErr(h, "games", "mc"); err == nil || !strings.Contains(err.Error(), `no manager configured for "ovh"`) {
		t.Fatalf("finalize error = %v, want the missing manager", err)
	}
	_ = getSet(t, c, "games", "mc") // still present: the finalizer was kept
}

// A deleted set whose records cannot be withdrawn keeps its finalizer.
func TestDeletedSetWithdrawalFailureKeepsFinalizer(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, _, c := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), deletingSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	fm.setDown(true)

	if err := reconcileErr(h, "games", "mc"); err == nil {
		t.Fatal("finalize while provider is down succeeded")
	}
	_ = getSet(t, c, "games", "mc") // still present: the finalizer was kept
}

// Deleting a set whose hosted records were published resyncs the hosted zone
// without them; a refused resync keeps the finalizer.
func TestDeletedHostedSetIsWithdrawnFromZone(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name    string
		refuse  bool
		wantErr bool
	}{
		{"resync", false, false},
		{"refused", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &testClock{t: base}
			zone := &flakyZoneManager{fakeManager: newFakeManager()}
			h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone},
				hostedZone("example-com", hostedApex), gameSet("mc", aRec("www.example.com", "203.0.113.1")))
			mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
			mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
			if tc.refuse {
				zone.putHostedErr = errFault
			}

			err := reconcileErr(h, "games", "mc")
			if tc.wantErr {
				if !errors.Is(err, errFault) {
					t.Fatalf("finalize error = %v, want the injected failure", err)
				}
				_ = getSet(t, c, "games", "mc") // still present: the finalizer was kept
				return
			}
			mustNoErr(t, err, "finalize")
			if n := len(zone.hosted[hostedApex].Records); n != 0 {
				t.Fatalf("hosted records after delete = %d, want 0", n)
			}
			var rs crd.DNSRecordSet
			if err := c.Get(ctx, keyFor("games", "mc"), &rs); !apierrors.IsNotFound(err) {
				t.Fatalf("set after finalize: err = %v, want NotFound", err)
			}
		})
	}
}

// A failed removal of the finalizer is returned, and the set stays until it works.
func TestDeletedSetFinalizerRemovalFailureIsReturned(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, fc, c := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": newFakeManager()},
		providerZone("example-com", testZone), deletingSet("mc", aRec("host.other.org", "192.0.2.1")))
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	fc.patchSetErr = errFault

	if err := reconcileErr(h, "games", "mc"); !errors.Is(err, errFault) {
		t.Fatalf("finalize error = %v, want the injected failure", err)
	}
	resetFaults(fc)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "finalize after recovery")
}
