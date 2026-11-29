package hub

import (
	"context"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestHealthMarksZonesUnreachableAfterGraceAndRecovers(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("initial state = %q", st)
	}

	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "failure inside grace")
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("state inside grace = %q, want Connected", st)
	}

	clock.t = clock.t.Add(90 * time.Second) // 2m30s of failures
	mustNoErr(t, h.CheckHealth(ctx), "failure after grace")
	if st := getZone(t, c, "example-com").Status.State; st != crd.ManagerUnreachable {
		t.Fatalf("state after grace = %q, want ManagerUnreachable", st)
	}

	fm.setDown(false)
	mustNoErr(t, h.CheckHealth(ctx), "recovery")
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("state after recovery = %q, want Connected", st)
	}
}

func TestHealthBlipShorterThanGraceChangesNothing(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "failure")
	fm.setDown(false)
	clock.t = clock.t.Add(time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "recovered")
	if st := getZone(t, c, "example-com").Status.State; st != crd.Connected {
		t.Fatalf("state after short blip = %q", st)
	}
}
