package hub

import (
	"errors"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Grace expiry marks only the active zones of the failing manager.
func TestHealthGraceMarksOnlyActiveZonesOfTheFailingManager(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	paused := providerZone("paused-com", "paused.example")
	paused.Spec.Paused = true
	ovh := providerZone("ovh-com", "ovh.example")
	ovh.Spec.Provider = "ovh"
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), paused, ovh)

	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "grace expiry")

	st := getZone(t, c, "example-com").Status
	if st.State != crd.ManagerUnreachable || !strings.Contains(st.Message, "manager rfc2136 has not answered since 2026-11-29T10:00:00Z") {
		t.Fatalf("active zone status = %+v", st)
	}
	if state := getZone(t, c, "paused-com").Status.State; state != "" {
		t.Fatalf("paused zone state = %q, want untouched", state)
	}
	if state := getZone(t, c, "ovh-com").Status.State; state != "" {
		t.Fatalf("zone of another manager state = %q, want untouched", state)
	}

	fm.setDown(false)
	mustNoErr(t, h.CheckHealth(ctx), "recovery")
	if state := getZone(t, c, "example-com").Status.State; state != crd.Connected {
		t.Fatalf("state after recovery = %q, want Connected", state)
	}
}

// A failed zone read or write at grace expiry is returned by CheckHealth.
func TestHealthGraceExpiryReportsZoneWriteFailures(t *testing.T) {
	cases := []struct {
		name  string
		fault func(*faultClient)
	}{
		{"list zones", func(f *faultClient) { f.listZoneErr = errFault }},
		{"zone status", func(f *faultClient) { f.statusZoneErr = errFault }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := &testClock{t: base}
			fm := newFakeManager()
			h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))
			fm.setDown(true)
			mustNoErr(t, h.CheckHealth(ctx), "first failure")
			tc.fault(fc)
			clock.t = clock.t.Add(3 * time.Minute)
			if err := h.CheckHealth(ctx); !errors.Is(err, errFault) {
				t.Fatalf("grace expiry error = %v, want the injected failure", err)
			}
		})
	}
}

// Each step of recovery reports its failure.
func TestRecoveryReportsFailureOfEachStep(t *testing.T) {
	cases := []struct {
		name  string
		fault func(*faultClient)
	}{
		{"list zones", func(f *faultClient) { f.listZoneErr = errFault }},
		{"zone status", func(f *faultClient) { f.statusZoneErr = errFault }},
		{"list sets", func(f *faultClient) { f.listSetErr = errFault }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := &testClock{t: base}
			fm := newFakeManager()
			h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone))
			fm.setDown(true)
			mustNoErr(t, h.CheckHealth(ctx), "first failure")
			clock.t = clock.t.Add(3 * time.Minute)
			mustNoErr(t, h.CheckHealth(ctx), "grace expiry")
			tc.fault(fc)
			fm.setDown(false)
			if err := h.CheckHealth(ctx); !errors.Is(err, errFault) {
				t.Fatalf("recovery error = %v, want the injected failure", err)
			}
		})
	}
}

// A hosted zone whose manager comes back is recovered from its remembered content.
// hostedRecoveryFixture publishes one hosted record, takes the zone manager down
// past the grace period, and brings it back up. The returned hub is ready for the
// recovering health check.
func hostedRecoveryFixture(t *testing.T, clock *testClock) (*Hub, client.Client, *flakyZoneManager) {
	t.Helper()
	ctx := t.Context()
	zone := &flakyZoneManager{fakeManager: newFakeManager()}
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	zone.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "grace expiry")
	if st := getZone(t, c, "example-com").Status.State; st != crd.ManagerUnreachable {
		t.Fatalf("zone state during outage = %q, want ManagerUnreachable", st)
	}
	zone.setDown(false)
	return h, c, zone
}

func TestHostedRecoveryReportsFailedResend(t *testing.T) {
	clock := &testClock{t: base}
	h, _, zone := hostedRecoveryFixture(t, clock)
	zone.putHostedErr = errFault
	if err := h.CheckHealth(t.Context()); !errors.Is(err, errFault) {
		t.Fatalf("recovery error = %v, want the resend failure", err)
	}
}

func TestHostedRecoveryResendsRememberedContent(t *testing.T) {
	clock := &testClock{t: base}
	h, c, zone := hostedRecoveryFixture(t, clock)
	_, _, before := zone.counts()
	mustNoErr(t, h.CheckHealth(t.Context()), "recovery")
	_, _, after := zone.counts()
	if after != before+1 {
		t.Fatalf("hosted writes during recovery = %d, want 1", after-before)
	}
	z := getZone(t, c, "example-com")
	if z.Status.State != crd.Connected {
		t.Fatalf("zone state after recovery = %q, want Connected", z.Status.State)
	}
	if got := zone.hosted[hostedApex].Serial; got != uint32(z.Status.Serial) {
		t.Fatalf("resent serial = %d, zone serial = %d; want them equal", got, z.Status.Serial)
	}
	if n := len(zone.hosted[hostedApex].Records); n != 1 {
		t.Fatalf("resent records = %d, want 1", n)
	}
}

// Without remembered content, recovery syncs the zone from scratch.
func TestHostedRecoveryWithoutRememberedContentSyncsZone(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex))
	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "grace expiry")
	fm.setDown(false)
	mustNoErr(t, h.CheckHealth(ctx), "recovery")

	z := getZone(t, c, "example-com")
	if z.Status.State != crd.Connected || z.Status.Serial == 0 {
		t.Fatalf("zone after recovery: state %q serial %d", z.Status.State, z.Status.Serial)
	}
	if _, _, hp := fm.counts(); hp != 1 {
		t.Fatalf("hosted writes = %d, want 1", hp)
	}
}

// Recovery requeues the record sets that are not settled, and only those.
func TestRecoveryRequeuesOnlySetsWithUnsettledRecords(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone),
		gameSet("ok", aRec("ok.example.com", "203.0.113.10")),
		gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	mustNoErr(t, reconcileErr(h, "games", "ok"), "publish ok")

	fm.setDown(true)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile mc while down")
	mustNoErr(t, h.CheckHealth(ctx), "first failure")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(ctx), "grace expiry")
	fm.setDown(false)
	mustNoErr(t, h.CheckHealth(ctx), "recovery")

	var queued []string
	for n := len(h.kick); n > 0; n-- {
		ev := <-h.kick
		queued = append(queued, ev.Object.GetNamespace()+"/"+ev.Object.GetName())
	}
	joined := strings.Join(queued, ",")
	if !strings.Contains(joined, "games/mc") || strings.Contains(joined, "games/ok") {
		t.Fatalf("requeued sets = %q, want games/mc and not games/ok", joined)
	}
}
