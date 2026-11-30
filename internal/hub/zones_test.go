package hub

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestZoneStateMapping(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		state string
	}{
		{"ok", nil, crd.Connected},
		{"credentials", &managerapi.Error{Code: managerapi.CodeCredentialsRejected}, crd.CredentialsRejected},
		{"zone not found", &managerapi.Error{Code: managerapi.CodeZoneNotFound}, crd.ZoneNotFound},
		{"no write", &managerapi.Error{Code: managerapi.CodeNoWritePermission}, crd.NoWritePermission},
		{"transport", errTransport, crd.ManagerUnreachable},
		{"rate limited", &managerapi.Error{Code: managerapi.CodeRateLimited, RetryAfterSeconds: 60}, crd.Pending},
		{"provider error", &managerapi.Error{Code: managerapi.CodeProviderError}, crd.Pending},
	}
	for _, tc := range cases {
		got, _ := zoneStateFor(tc.err)
		if got != tc.state {
			t.Errorf("%s: state = %q, want %q", tc.name, got, tc.state)
		}
	}
}

func TestZoneCheckRunsOnNewZoneAndAnnotationChange(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	zone := providerZone("example-com", testZone)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, zone)

	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if fm.checks != 1 {
		t.Fatalf("checks after create = %d, want 1", fm.checks)
	}
	z := getZone(t, c, "example-com")
	if z.Status.State != crd.Connected || z.Status.LastSyncTime == nil {
		t.Fatalf("zone status = %+v, want Connected with a sync time", z.Status)
	}

	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if fm.checks != 1 {
		t.Fatalf("unchanged zone was checked again: %d", fm.checks)
	}

	z = getZone(t, c, "example-com")
	z.Annotations = map[string]string{testAnnotation: "2026-11-29T10:00:00Z"}
	mustNoErr(t, c.Update(ctx, z), "set test annotation")
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile after annotation: %v", err)
	}
	if fm.checks != 2 {
		t.Fatalf("annotation change did not run the write test: %d checks", fm.checks)
	}
}

func TestZoneCheckFailureSetsState(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	fm.checkErr = &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "bad key"}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))

	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	z := getZone(t, c, "example-com")
	if z.Status.State != crd.CredentialsRejected {
		t.Fatalf("state = %q, want CredentialsRejected", z.Status.State)
	}
}

func TestZoneDeleteWithdrawsOwnedRecords(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	seedOwned(t, fm, "c1", "games", "mc", testZone, "_minecraft._tcp.play.example.com", "SRV", "0 0 25565 play.example.com.")
	fm.set(testZone, "www.example.com", "A", "198.51.100.1") // unowned: must stay
	zone := providerZone("example-com", testZone)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, zone)
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	mustNoErr(t, c.Delete(ctx, getZone(t, c, "example-com")), "delete zone")
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	if fm.has(testZone, "play.example.com", "A") || fm.has(testZone, "_minecraft._tcp.play.example.com", "SRV") {
		t.Fatal("owned records remain after zone delete")
	}
	if !fm.has(testZone, "www.example.com", "A") {
		t.Fatal("unowned record was removed by zone delete")
	}
	var z crd.DNSZone
	if err := c.Get(ctx, client.ObjectKey{Name: "example-com"}, &z); !apierrors.IsNotFound(err) {
		t.Fatalf("zone still exists after finalize: %v", err)
	}
}

func TestZoneDeleteWhenPausedKeepsRecords(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	zone := providerZone("example-com", testZone)
	zone.Spec.Paused = true
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, zone)
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	mustNoErr(t, c.Delete(ctx, getZone(t, c, "example-com")), "delete zone")
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("finalize paused zone: %v", err)
	}
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("paused zone deletion removed records")
	}
	var z crd.DNSZone
	if err := c.Get(ctx, client.ObjectKey{Name: "example-com"}, &z); !apierrors.IsNotFound(err) {
		t.Fatalf("paused zone still exists after finalize: %v", err)
	}
}

func TestZoneDeleteKeepsFinalizerWhileManagerDown(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	mustNoErr(t, c.Delete(ctx, getZone(t, c, "example-com")), "delete zone")
	fm.setDown(true)
	if _, err := h.ReconcileZone(ctx, "example-com"); err == nil {
		t.Fatal("zone finalize while manager down returned no error")
	}
	if !controllerHasZoneFinalizer(getZone(t, c, "example-com")) {
		t.Fatal("zone finalizer removed while manager was unreachable")
	}
}

func controllerHasZoneFinalizer(z *crd.DNSZone) bool {
	for _, f := range z.Finalizers {
		if f == ZoneFinalizer {
			return true
		}
	}
	return false
}
