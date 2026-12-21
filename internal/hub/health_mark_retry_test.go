package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// zoneFaultClient fails the status patches of one named DNSZone and counts the
// status patches of all others.
type zoneFaultClient struct {
	client.Client
	failZone string
	patches  int
}

// Status returns a status writer that fails for failZone.
func (f *zoneFaultClient) Status() client.SubResourceWriter {
	return &zoneFaultWriter{SubResourceWriter: f.Client.Status(), faults: f}
}

type zoneFaultWriter struct {
	client.SubResourceWriter
	faults *zoneFaultClient
}

func (w *zoneFaultWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if obj.GetName() == w.faults.failZone {
		return errFault
	}
	w.faults.patches++
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// A zone that could not be marked unreachable does not stop the zones after it,
// and is marked by a later failing check. Once all are marked, nothing is
// written again.
func TestMarkingZonesUnreachableIsRetried(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("a-example", "a.example"), providerZone("b-example", "b.example"))
	fc := &zoneFaultClient{Client: c, failZone: "a-example"}
	h.c = fc

	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	if err := h.CheckHealth(ctx); !errors.Is(err, errFault) {
		t.Fatalf("grace expiry error = %v, want the injected failure", err)
	}
	if st := getZone(t, c, "b-example").Status.State; st != crd.ManagerUnreachable {
		t.Fatalf("zone after the failing one = %q, want ManagerUnreachable", st)
	}

	fc.failZone = ""
	mustNoErr(t, h.CheckHealth(ctx), "next failing check")
	if st := getZone(t, c, "a-example").Status.State; st != crd.ManagerUnreachable {
		t.Fatalf("zone whose marking failed = %q, want ManagerUnreachable after the retry", st)
	}

	before := fc.patches
	mustNoErr(t, h.CheckHealth(ctx), "failing check after marking")
	if fc.patches != before {
		t.Fatalf("marked zones were written %d more times, want none", fc.patches-before)
	}
}

// A second outage marks the zones again.
func TestZonesAreMarkedAgainInALaterOutage(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))

	for _, outage := range []string{"first", "second"} {
		fm.setDown(true)
		mustNoErr(t, h.CheckHealth(ctx), outage+" outage starts")
		clock.t = clock.t.Add(3 * time.Minute)
		mustNoErr(t, h.CheckHealth(ctx), outage+" outage past the grace period")
		if st := getZone(t, c, "example-com").Status.State; st != crd.ManagerUnreachable {
			t.Fatalf("state in the %s outage = %q, want ManagerUnreachable", outage, st)
		}
		fm.setDown(false)
		mustNoErr(t, h.CheckHealth(ctx), outage+" recovery")
	}
}
