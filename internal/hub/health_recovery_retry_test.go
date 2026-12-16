package hub

import (
	"errors"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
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
