package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A zone status read from a cache that has not seen the hub's last write
// must not make the hub reuse a serial: the next content builds on the
// content the hub last sent, and keeps its journal.
func TestHostedSerialBuildsOnLastSentContentWhenStatusIsStale(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)

	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", "203.0.113.2")}
	mustNoErr(t, c.Update(ctx, cur), "change record")
	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	sent := fm.hosted[hostedApex]
	if len(sent.Journal) != 1 {
		t.Fatalf("journal after the second sync = %d entries, want 1", len(sent.Journal))
	}

	// The status goes back to what the first sync wrote, as a lagging
	// cache would show it.
	z := getZone(t, c, "example-com")
	z.Status.Serial = int64(sent.Serial) - 1
	z.Status.Journal = nil
	mustNoErr(t, c.Status().Update(ctx, z), "stale status")

	cur = getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", "203.0.113.3")}
	mustNoErr(t, c.Update(ctx, cur), "change record again")
	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	next := fm.hosted[hostedApex]
	if next.Serial != sent.Serial+1 {
		t.Fatalf("serial after a stale status = %d, want %d (one above the last sent)", next.Serial, sent.Serial+1)
	}
	if len(next.Journal) != 2 || next.Journal[0].Serial != sent.Serial || next.Journal[1].Serial != next.Serial {
		t.Fatalf("journal = %+v, want the entries for %d and %d", next.Journal, sent.Serial, next.Serial)
	}
}

// hangingManager answers Health only once another manager was asked, or when
// its call context ends.
type hangingManager struct {
	*fakeManager
	other       <-chan struct{}
	sawOther    bool
	hadDeadline bool
}

func (m *hangingManager) Health(ctx context.Context) (managerapi.HealthResponse, error) {
	deadline, ok := ctx.Deadline()
	m.hadDeadline = ok && time.Until(deadline) <= healthCallTimeout
	select {
	case <-m.other:
		m.sawOther = true
		return managerapi.HealthResponse{}, errTransport
	case <-ctx.Done():
		return managerapi.HealthResponse{}, ctx.Err()
	}
}

// signallingManager closes called when its Health is asked.
type signallingManager struct {
	*fakeManager
	called chan struct{}
}

func (m *signallingManager) Health(ctx context.Context) (managerapi.HealthResponse, error) {
	close(m.called)
	return m.fakeManager.Health(ctx)
}

// A manager that hangs does not hold up the health checks of the others: all
// managers are asked at once, each call with its own time limit.
func TestHealthChecksManagersConcurrentlyWithACallLimit(t *testing.T) {
	called := make(chan struct{})
	hung := &hangingManager{fakeManager: newFakeManager(), other: called}
	quick := &signallingManager{fakeManager: newFakeManager(), called: called}
	// "cloudflare" sorts before "rfc2136": asked one after the other, the hung
	// manager would wait out its whole time limit before the other is asked.
	h, _ := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"cloudflare": hung, "rfc2136": quick})

	done := make(chan error, 1)
	go func() { done <- h.CheckHealth(t.Context()) }()
	select {
	case err := <-done:
		mustNoErr(t, err, "health check")
	case <-time.After(healthCallTimeout / 2):
		t.Fatal("health check did not finish while one manager hung")
	}
	if !hung.sawOther {
		t.Fatal("the hung manager was not asked at the same time as the other one")
	}
	if !hung.hadDeadline {
		t.Fatalf("the health call had no deadline within %s", healthCallTimeout)
	}
}

// ownedFailingManager passes the zone check but cannot list owned records.
type ownedFailingManager struct {
	*fakeManager
}

func (m *ownedFailingManager) Owned(context.Context, string, string) (managerapi.OwnedResponse, error) {
	return managerapi.OwnedResponse{}, errors.New("owned listing failed")
}

// A passed zone check whose owned-record count cannot be read keeps the count
// the status holds, instead of writing 0.
func TestZoneCheckKeepsOwnedCountWhenItCannotBeRead(t *testing.T) {
	ctx := t.Context()
	z := providerZone("example-com", "example.com")
	m := &ownedFailingManager{fakeManager: newFakeManager()}
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"rfc2136": m}, z)

	cur := getZone(t, c, "example-com")
	cur.Status.OwnedRecords = 7
	mustNoErr(t, c.Status().Update(ctx, cur), "seed owned count")

	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("ReconcileZone: %v", err)
	}
	got := getZone(t, c, "example-com").Status
	if got.State != crd.Connected {
		t.Fatalf("state = %q, want Connected", got.State)
	}
	if got.OwnedRecords != 7 {
		t.Fatalf("ownedRecords = %d, want the 7 it held before", got.OwnedRecords)
	}
	if got.LastSyncTime == nil {
		t.Fatal("lastSyncTime was not set by the passed check")
	}
}
