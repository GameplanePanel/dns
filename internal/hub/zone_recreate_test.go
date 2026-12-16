package hub

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A zone removed and created again under the same name is tested again, even
// though its generation and test annotation match the zone checked before.
func TestRecreatedZoneIsCheckedAgain(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))

	removeZone(t, h, c) // checks the zone once, then runs its finalizer
	if fm.checks != 1 {
		t.Fatalf("checks before the zone was recreated = %d, want 1", fm.checks)
	}
	h.mu.Lock()
	_, kept := h.checked["example-com"]
	h.mu.Unlock()
	if kept {
		t.Fatal("the check of a removed zone was kept")
	}

	mustNoErr(t, c.Create(ctx, providerZone("example-com", testZone)), "recreate zone")
	_, err := h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile recreated zone")
	if fm.checks != 2 {
		t.Fatalf("checks = %d, want 2: the recreated zone skipped its write test", fm.checks)
	}
	if z := getZone(t, c, "example-com"); z.Status.State != crd.Connected {
		t.Fatalf("state of the recreated zone = %q, want Connected", z.Status.State)
	}
}

// A zone replaced by a new object the hub never saw removed (its finalizer
// stripped by hand) is told apart by its UID and tested again.
func TestReplacedZoneWithNewUIDIsCheckedAgain(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	first := providerZone("example-com", testZone)
	first.UID = types.UID("uid-first")
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, first)

	_, err := h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile")
	if fm.checks != 1 {
		t.Fatalf("checks = %d, want 1", fm.checks)
	}

	old := getZone(t, c, "example-com")
	orig := old.DeepCopy()
	controllerutil.RemoveFinalizer(old, ZoneFinalizer)
	mustNoErr(t, c.Patch(ctx, old, client.MergeFrom(orig)), "strip finalizer")
	mustNoErr(t, c.Delete(ctx, old), "delete zone")
	second := providerZone("example-com", testZone)
	second.UID = types.UID("uid-second")
	mustNoErr(t, c.Create(ctx, second), "create replacement zone")

	_, err = h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile replacement zone")
	if fm.checks != 2 {
		t.Fatalf("checks = %d, want 2: the replacement zone skipped its write test", fm.checks)
	}
}
