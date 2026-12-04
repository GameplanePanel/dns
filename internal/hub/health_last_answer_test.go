package hub

import (
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A manager that answered and then stopped is marked by the check that falls
// healthGrace after its last answer, even when that check runs a moment early,
// and not before: the first failed check comes up to one interval after the
// stop, so counting from it would be late (spec 046 US5, "within 2 minutes").
func TestHealthMarksUnreachableWithinGraceOfLastAnswer(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))

	mustNoErr(t, h.CheckHealth(ctx), "last answer")
	fm.setDown(true)
	for _, after := range []time.Duration{healthInterval, 2 * healthInterval, 3 * healthInterval, 100 * time.Second} {
		clock.t = base.Add(after)
		mustNoErr(t, h.CheckHealth(ctx), "failure inside grace")
		if st := getZone(t, c, "example-com").Status.State; st == crd.ManagerUnreachable {
			t.Fatalf("marked unreachable %s after the last answer, want not before %s", after, healthGrace-healthInterval/2)
		}
	}

	clock.t = base.Add(healthGrace - time.Second)
	mustNoErr(t, h.CheckHealth(ctx), "check at grace")
	if st := getZone(t, c, "example-com").Status.State; st != crd.ManagerUnreachable {
		t.Fatalf("state %s after the last answer = %q, want ManagerUnreachable", clock.t.Sub(base), st)
	}
}
