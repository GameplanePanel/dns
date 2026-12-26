package hub

import (
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A chart upgrade restarts the hub and the zone manager together. The new hub
// can send the hosted content to the old zone manager, which is replaced before
// the hub's first health check. The new one must still get the content.
func TestHostedContentIsResentAfterRestartBeforeFirstHealthCheck(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	zone := &restartingManager{fakeManager: newFakeManager(), instance: "old"}
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	_, _, before := zone.counts()

	zone.instance = "new"
	mustNoErr(t, h.CheckHealth(ctx), "first health check")
	_, _, after := zone.counts()
	if after != before+1 {
		t.Fatalf("hosted writes after the restart = %d, want 1", after-before)
	}
	z := getZone(t, c, "example-com")
	if got := zone.hosted[hostedApex].Serial; got != uint32(z.Status.Serial) {
		t.Fatalf("resent serial = %d, zone serial = %d; want them equal", got, z.Status.Serial)
	}

	mustNoErr(t, h.CheckHealth(ctx), "second health check")
	if _, _, n := zone.counts(); n != after {
		t.Fatalf("hosted writes after the second check = %d, want none", n-after)
	}
}
