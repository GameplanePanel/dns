package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A recovery whose hosted resend fails runs again on the next answer, so the
// zone manager gets its content back once it accepts it.
func TestFailedHostedRecoveryIsRetried(t *testing.T) {
	clock := &testClock{t: base}
	h, c, zone := hostedRecoveryFixture(t, clock)
	zone.putHostedErr = errFault
	if err := h.CheckHealth(t.Context()); !errors.Is(err, errFault) {
		t.Fatalf("recovery error = %v, want the resend failure", err)
	}

	zone.putHostedErr = nil
	_, _, before := zone.counts()
	mustNoErr(t, h.CheckHealth(t.Context()), "retried recovery")
	_, _, after := zone.counts()
	if after != before+1 {
		t.Fatalf("hosted writes on the next answer = %d, want 1: the failed recovery was not retried", after-before)
	}
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("zone state after the retry = %q, want Connected", st)
	}

	// Once recovered, a further answer does not resend again.
	mustNoErr(t, h.CheckHealth(t.Context()), "steady health check")
	if _, _, again := zone.counts(); again != after {
		t.Fatalf("hosted writes after recovery = %d, want none", again-after)
	}
}

// apexFailingManager refuses hosted content for one zone only.
type apexFailingManager struct {
	*fakeManager
	failApex string
}

func (f *apexFailingManager) PutHosted(ctx context.Context, zone string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	if zone == f.failApex {
		return managerapi.HostedResponse{}, errFault
	}
	return f.fakeManager.PutHosted(ctx, zone, content)
}

// One hosted zone whose resend fails does not stop the recovery of the others.
func TestRecoveryContinuesPastAFailingZone(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	const failing = "a.example.org"
	zone := &apexFailingManager{fakeManager: newFakeManager(), failApex: failing}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone},
		hostedZone("a-example-org", failing), hostedZone("example-com", hostedApex))

	zone.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "grace expiry")
	zone.setDown(false)

	if err := h.CheckHealth(ctx); !errors.Is(err, errFault) {
		t.Fatalf("recovery error = %v, want the failing zone's error", err)
	}
	zone.mu.Lock()
	_, resent := zone.hosted[hostedApex]
	zone.mu.Unlock()
	if !resent {
		t.Fatal("the zone after the failing one was not resent")
	}
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("state of the recovered zone = %q, want Connected", st)
	}
}
