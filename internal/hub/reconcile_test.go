package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

const testZone = "example.com"

var base = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

func keyFor(ns, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}

// seedOwned writes a record and its marker as server ownerName of cluster would.
func seedOwned(t *testing.T, fm *fakeManager, cluster, ns, ownerName, zone, recordName, recordType string, values ...string) {
	t.Helper()
	mk := owner.Marker{Cluster: cluster, Namespace: ns, Name: ownerName, Type: recordType}.String()
	_, err := fm.PutRecord(context.Background(), zone, managerapi.PutRecordRequest{
		Record: managerapi.Record{Name: recordName, Type: recordType, TTL: 300, Values: values},
		Marker: mk,
	})
	mustNoErr(t, err, "seed owned record")
}

func TestPublishCreatesRecordsAndMarkers(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	got := getSet(t, c, "games", "mc")
	if !hasFinalizer(got) {
		t.Fatal("record set has no withdraw finalizer")
	}
	a := statusOf(got.Status.Records, "play.example.com", "A")
	srv := statusOf(got.Status.Records, "_minecraft._tcp.play.example.com", "SRV")
	if a == nil || a.State != crd.RecordStatePublished || srv == nil || srv.State != crd.RecordStatePublished {
		t.Fatalf("statuses: %s", describe(got.Status.Records))
	}
	if v := fm.values(testZone, "play.example.com", "A"); len(v) != 1 || v[0] != "203.0.113.7" {
		t.Fatalf("A values at provider = %v", v)
	}
	if fm.markerOwner(testZone, "play.example.com", "A") != "mc" {
		t.Fatal("A record has no marker naming the server")
	}
	if fm.markerOwner(testZone, "_minecraft._tcp.play.example.com", "SRV") != "mc" {
		t.Fatal("SRV record has no marker naming the server")
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}

	// Applying the same order again writes nothing (FR-014).
	puts, _, _ := fm.counts()
	_, err = h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "second reconcile")
	if p2, _, _ := fm.counts(); p2 != puts {
		t.Fatalf("second reconcile wrote %d records, want 0", p2-puts)
	}
}

func TestUnownedMatchingRecordIsPresentAndNotWritten(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.set(testZone, "play.example.com", "A", "203.0.113.7")
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	a := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePresent {
		t.Fatalf("A status = %+v, want Present", a)
	}
	if puts, _, _ := fm.counts(); puts != 0 {
		t.Fatalf("wrote %d records over an unowned matching record, want 0", puts)
	}
	if fm.markerOwner(testZone, "play.example.com", "A") != "" {
		t.Fatal("hub wrote a marker over an unowned record")
	}
}

func TestUnownedDifferentRecordIsNeverOverwritten(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.set(testZone, "play.example.com", "A", "198.51.100.1")
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	a := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStateNotPublished || a.Reason != "Not published: record exists and is not owned by Gameplane" {
		t.Fatalf("A status = %+v", a)
	}
	if v := fm.values(testZone, "play.example.com", "A"); len(v) != 1 || v[0] != "198.51.100.1" {
		t.Fatalf("unowned record changed to %v", v)
	}
	if puts, deletes, _ := fm.counts(); puts != 0 || deletes != 0 {
		t.Fatalf("writes = %d puts, %d deletes; want none", puts, deletes)
	}
}

func TestNameOwnedByOtherServerIsNotPublished(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "other", testZone, "play.example.com", "A", "198.51.100.1")
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	a := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStateNotPublished || a.Reason != "Not published: name owned by server other" {
		t.Fatalf("A status = %+v", a)
	}
	if fm.markerOwner(testZone, "play.example.com", "A") != "other" {
		t.Fatal("another server's record was taken over")
	}
}

func TestSharedHostnameSecondServerPublishesSRVOnly(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "a", testZone, "play.example.com", "A", "203.0.113.7")
	fm.set(testZone, "play.example.com", "A", "203.0.113.7")
	setB := gameSet("b",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_second._tcp.play.example.com", "0 0 25566 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), setB)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "b"))
	mustNoErr(t, err, "reconcile b")

	got := getSet(t, c, "games", "b")
	a := statusOf(got.Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStateNotPublished || a.Reason != "Not published: name owned by server a" {
		t.Fatalf("second server A = %+v", a)
	}
	srv := statusOf(got.Status.Records, "_second._tcp.play.example.com", "SRV")
	if srv == nil || srv.State != crd.RecordStatePublished {
		t.Fatalf("second server SRV = %+v, want Published", srv)
	}
	if fm.markerOwner(testZone, "play.example.com", "A") != "a" {
		t.Fatal("shared address record changed owner")
	}
}

func TestSRVNotPublishedWhenHostnamePointsElsewhere(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "a", testZone, "play.example.com", "A", "203.0.113.7")
	set := gameSet("b",
		aRec("play.example.com", "203.0.113.9"),
		srvRec("_second._tcp.play.example.com", "0 0 25566 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "b"))
	mustNoErr(t, err, "reconcile")

	srv := statusOf(getSet(t, c, "games", "b").Status.Records, "_second._tcp.play.example.com", "SRV")
	if srv == nil || srv.State != crd.RecordStateNotPublished || srv.Reason != "Not published: play.example.com points to server a's address" {
		t.Fatalf("SRV = %+v", srv)
	}
	if fm.has(testZone, "_second._tcp.play.example.com", "SRV") {
		t.Fatal("SRV was written although the hostname points elsewhere")
	}
}

func TestSRVWithoutAddressRecordIsNotPublished(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc", srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	srv := statusOf(getSet(t, c, "games", "mc").Status.Records, "_minecraft._tcp.play.example.com", "SRV")
	if srv == nil || srv.State != crd.RecordStateNotPublished || srv.Reason != "Not published: no address record for play.example.com" {
		t.Fatalf("SRV = %+v", srv)
	}
}

func TestReadFailureLeavesRecordPending(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.readErr = errors.New("provider returned 500")
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	res, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	a := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePending {
		t.Fatalf("A = %+v, want Pending", a)
	}
	if res.RequeueAfter <= 0 {
		t.Fatal("pending record was not requeued")
	}
	if puts, deletes, _ := fm.counts(); puts != 0 || deletes != 0 {
		t.Fatal("hub wrote while it could not read the zone")
	}
}

func TestQueuedWhileManagerDownIsAppliedWhenBack(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.setDown(true)
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	if _, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc")); err != nil {
		t.Fatalf("reconcile while down: %v", err)
	}
	a := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePending {
		t.Fatalf("A while down = %+v, want Pending", a)
	}

	// Still inside the backoff window: no call, still Pending.
	fm.setDown(false)
	if _, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc")); err != nil {
		t.Fatalf("reconcile inside backoff: %v", err)
	}
	if puts, _, _ := fm.counts(); puts != 0 {
		t.Fatal("hub called the provider inside the backoff window")
	}

	clock.t = clock.t.Add(10 * time.Second)
	if _, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc")); err != nil {
		t.Fatalf("reconcile after backoff: %v", err)
	}
	a = statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePublished {
		t.Fatalf("A after recovery = %+v, want Published", a)
	}
}

func TestWithdrawOnDeleteRemovesOwnedRecords(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "withdraw")

	if fm.has(testZone, "play.example.com", "A") || fm.has(testZone, "_minecraft._tcp.play.example.com", "SRV") {
		t.Fatal("owned records remain after withdraw")
	}
	var rs crd.DNSRecordSet
	err := c.Get(ctx, client.ObjectKey{Namespace: "games", Name: "mc"}, &rs)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("record set still exists after withdraw: %v", err)
	}
}

func TestWithdrawKeepsFinalizerWhileManagerDown(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	fm.setDown(true)
	if err := reconcileErr(h, "games", "mc"); err == nil {
		t.Fatal("withdraw while down returned no error; the finalizer would be removed")
	}
	left := getSet(t, c, "games", "mc")
	if !hasFinalizer(left) {
		t.Fatal("finalizer removed while the manager was unreachable")
	}
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("record deleted while the manager was unreachable")
	}

	fm.setDown(false)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "withdraw after recovery")
	if fm.has(testZone, "play.example.com", "A") {
		t.Fatal("record remains after withdraw succeeded")
	}
}

func TestRemovedRecordIsWithdrawn(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("play.example.com", "203.0.113.7")}
	mustNoErr(t, c.Update(ctx, cur), "drop SRV from spec")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile after drop")

	if fm.has(testZone, "_minecraft._tcp.play.example.com", "SRV") {
		t.Fatal("removed SRV record still published")
	}
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("kept A record was withdrawn")
	}
	got := getSet(t, c, "games", "mc")
	if statusOf(got.Status.Records, "_minecraft._tcp.play.example.com", "SRV") != nil {
		t.Fatalf("removed record still in status: %s", describe(got.Status.Records))
	}
}

func TestAddressHandOverKeepsRecordWhenAnotherServerTakesIt(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	setA := gameSet("a",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	setB := gameSet("b",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_second._tcp.play.example.com", "0 0 25566 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), setA, setB)
	mustNoErr(t, reconcileErr(h, "games", "a"), "publish a")
	mustNoErr(t, reconcileErr(h, "games", "b"), "publish b")

	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "a")), "delete a")
	mustNoErr(t, reconcileErr(h, "games", "a"), "withdraw a")

	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("shared address record was deleted on hand-over")
	}
	if owner := fm.markerOwner(testZone, "play.example.com", "A"); owner != "b" {
		t.Fatalf("A owner after hand-over = %q, want b", owner)
	}
	if fm.has(testZone, "_minecraft._tcp.play.example.com", "SRV") {
		t.Fatal("withdrawn SRV record still published")
	}
	if !fm.has(testZone, "_second._tcp.play.example.com", "SRV") {
		t.Fatal("remaining server's SRV record was removed")
	}
}

func TestDependentSRVWithdrawnWhenAddressGoes(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	setA := gameSet("a",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	// b shares the hostname with its own, different, address: no hand-over.
	setB := gameSet("b",
		aRec("play.example.com", "203.0.113.9"),
		srvRec("_second._tcp.play.example.com", "0 0 25566 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), setA, setB)
	mustNoErr(t, reconcileErr(h, "games", "a"), "publish a")
	// Seed b's SRV as if it had been published while the address still matched.
	seedOwned(t, fm, "c1", "games", "b", testZone, "_second._tcp.play.example.com", "SRV", "0 0 25566 play.example.com.")
	mustNoErr(t, reconcileErr(h, "games", "b"), "reconcile b")
	if srv := statusOf(getSet(t, c, "games", "b").Status.Records, "_second._tcp.play.example.com", "SRV"); srv == nil || srv.State != crd.RecordStatePublished {
		t.Fatalf("b SRV before withdraw = %+v", srv)
	}

	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "a")), "delete a")
	mustNoErr(t, reconcileErr(h, "games", "a"), "withdraw a")

	if fm.has(testZone, "_second._tcp.play.example.com", "SRV") {
		t.Fatal("dependent SRV kept after its address record was removed")
	}
	srv := statusOf(getSet(t, c, "games", "b").Status.Records, "_second._tcp.play.example.com", "SRV")
	if srv == nil || srv.State != crd.RecordStateNotPublished || srv.Reason != "Not published: no address record for play.example.com" {
		t.Fatalf("b SRV status after withdraw = %+v", srv)
	}
}

func reconcileErr(h *Hub, ns, name string) error {
	_, err := h.ReconcileRecordSet(context.Background(), keyFor(ns, name))
	return err
}

func hasFinalizer(rs *crd.DNSRecordSet) bool {
	for _, f := range rs.Finalizers {
		if f == crd.WithdrawFinalizer {
			return true
		}
	}
	return false
}

func TestPausedProviderZoneGetsNoChange(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	zone := providerZone("example-com", testZone)
	zone.Spec.Paused = true
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, zone,
		gameSet("mc", aRec("play.example.com", "203.0.113.7")))

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	if puts, deletes, _ := fm.counts(); puts != 0 || deletes != 0 {
		t.Fatalf("paused zone got %d writes and %d deletes, want none", puts, deletes)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStatePending || st.Reason != "Pending: zone is paused" {
		t.Fatalf("record status = %+v, want Pending: zone is paused", st)
	}
}
