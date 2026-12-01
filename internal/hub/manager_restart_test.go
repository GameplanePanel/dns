package hub

import (
	"context"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// restartingManager is a fakeManager whose health answer carries a process
// instance the test can change, as a manager restart does.
type restartingManager struct {
	*fakeManager
	instance string
}

func (r *restartingManager) Health(ctx context.Context) (managerapi.HealthResponse, error) {
	resp, err := r.fakeManager.Health(ctx)
	if err != nil {
		return resp, err
	}
	resp.Instance = r.instance
	return resp, nil
}

// A zone manager restart between two health checks (never down long enough to
// be marked) gets the hosted content back with the same serial.
func TestHealthResendsHostedContentAfterQuickRestart(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	zone := &restartingManager{fakeManager: newFakeManager(), instance: "first"}
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	mustNoErr(t, h.CheckHealth(ctx), "first health check")
	_, _, before := zone.counts()

	zone.instance = "second"
	mustNoErr(t, h.CheckHealth(ctx), "health check after restart")
	_, _, after := zone.counts()
	if after != before+1 {
		t.Fatalf("hosted writes after restart = %d, want 1", after-before)
	}
	z := getZone(t, c, "example-com")
	if z.Status.State != crd.Connected {
		t.Fatalf("zone state after restart = %q, want Connected", z.Status.State)
	}
	if got := zone.hosted[hostedApex].Serial; got != uint32(z.Status.Serial) {
		t.Fatalf("resent serial = %d, zone serial = %d; want them equal", got, z.Status.Serial)
	}
	if n := len(zone.hosted[hostedApex].Records); n != 1 {
		t.Fatalf("resent records = %d, want 1", n)
	}
}

// The same instance on every check, and the first instance the hub sees, send
// nothing again.
func TestHealthSameInstanceResendsNothing(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	zone := &restartingManager{fakeManager: newFakeManager(), instance: "only"}
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	_, _, before := zone.counts()

	for i := range 3 {
		mustNoErr(t, h.CheckHealth(ctx), "health check")
		if _, _, n := zone.counts(); n != before {
			t.Fatalf("hosted writes after check %d = %d, want none", i+1, n-before)
		}
	}
}

// A manager that reports no instance (an older build) never counts as restarted.
func TestHealthEmptyInstanceIsNotARestart(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	zone := &restartingManager{fakeManager: newFakeManager(), instance: "first"}
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	mustNoErr(t, h.CheckHealth(ctx), "first health check")
	_, _, before := zone.counts()

	zone.instance = ""
	mustNoErr(t, h.CheckHealth(ctx), "health check without instance")
	zone.instance = "first"
	mustNoErr(t, h.CheckHealth(ctx), "health check with the old instance again")
	if _, _, n := zone.counts(); n != before {
		t.Fatalf("hosted writes = %d, want none", n-before)
	}
}
