package hub

import (
	"errors"
	"math"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestBuildHostedOrdersServersByNamespaceThenName(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	zones := []crd.DNSZone{*z}
	early := gameSet("early", aRec("www.example.com", "203.0.113.1"))
	early.Namespace = "aa"
	late := gameSet("late", aRec("www.example.com", "203.0.113.2"))
	late.Namespace = "zz"
	first := gameSet("first", aRec("api.example.com", "203.0.113.10"))
	second := gameSet("second", aRec("api.example.com", "203.0.113.20"))
	// The input is out of order, so the sort decides the winners.
	sets := []crd.DNSRecordSet{*late, *second, *first, *early}

	recs, statuses := buildHosted(z, zones, sets, "gameplane")
	if len(recs) != 2 || recs[0].Name != "api.example.com" || recs[0].Values[0] != "203.0.113.10" || recs[1].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v", recs)
	}
	if st := statusOf(statuses[keyFor("zz", "late")], "www.example.com", "A"); st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server early" {
		t.Fatalf("late status = %+v", st)
	}
	if st := statusOf(statuses[keyFor("games", "second")], "api.example.com", "A"); st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server first" {
		t.Fatalf("second status = %+v", st)
	}
}

func TestBuildHostedSkipsDeletingAndForeignRecordsAndOrdersTypes(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	other := hostedZone("other-com", "other.example")
	zones := []crd.DNSZone{*z, *other}

	deleting := gameSet("gone", aRec("gone.example.com", "203.0.113.50"))
	deleting.DeletionTimestamp = &metav1.Time{Time: base}
	foreign := gameSet("foreign", aRec("www.other.example", "198.51.100.1"))
	mixed := gameSet("mix",
		aRec("www.example.com", "203.0.113.1"),
		crd.RecordSpec{Name: "www.example.com", Type: "AAAA", TTL: 300, Values: []string{"2001:db8::1"}},
	)

	recs, statuses := buildHosted(z, zones, []crd.DNSRecordSet{*deleting, *foreign, *mixed}, "gameplane")
	if len(recs) != 2 || recs[0].Type != "A" || recs[1].Type != "AAAA" {
		t.Fatalf("hosted records = %+v, want A then AAAA", recs)
	}
	if _, ok := statuses[keyFor("games", "gone")]; ok {
		t.Fatal("deleting record set got a status entry")
	}
	if _, ok := statuses[keyFor("games", "foreign")]; ok {
		t.Fatal("record set routed to another zone got a status entry in this zone")
	}
}

func TestSyncHostedWithoutZoneManagerFailsAndAbsentZoneIsIgnored(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, _ := newTestHub(t, clock, nil, hostedZone("example-com", hostedApex))

	if _, err := h.syncHosted(ctx, hostedApex, false); err == nil || !strings.Contains(err.Error(), `no manager configured for "zone"`) {
		t.Fatalf("sync without zone manager: err = %v", err)
	}
	res, err := h.syncHosted(ctx, "absent.example", false)
	if err != nil || res != nil {
		t.Fatalf("sync of absent zone = %v, %v; want nil, nil", res, err)
	}
}

func TestSyncHostedReturnsListFailures(t *testing.T) {
	cases := []struct {
		name  string
		fault func(*faultClient)
	}{
		{"list zones", func(f *faultClient) { f.listZoneErr = errFault }},
		{"list sets", func(f *faultClient) { f.listSetErr = errFault }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &testClock{t: base}
			h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"zone": newFakeManager()}, hostedZone("example-com", hostedApex))
			tc.fault(fc)
			if _, err := h.syncHosted(t.Context(), hostedApex, false); !errors.Is(err, errFault) {
				t.Fatalf("sync error = %v, want the injected failure", err)
			}
		})
	}
}

// A drop empties the zone and marks the records of its sets as withdrawn.
func TestSyncHostedDropEmptiesZoneAndMarksRecordsNotPublished(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	if n := len(fm.hosted[hostedApex].Records); n != 1 {
		t.Fatalf("published records = %d, want 1", n)
	}

	if _, err := h.syncHosted(ctx, hostedApex, true); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if n := len(fm.hosted[hostedApex].Records); n != 0 {
		t.Fatalf("records after drop = %d, want 0", n)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "www.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: zone is being removed" {
		t.Fatalf("status after drop = %+v", st)
	}
}

// A paused hosted zone keeps its content and sends nothing.
func TestSyncHostedPausedZoneHoldsContentAndMarksRecordsPending(t *testing.T) {
	clock := &testClock{t: base}
	fm := newFakeManager()
	zone := hostedZone("example-com", hostedApex)
	zone.Spec.Paused = true
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, zone, set)

	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile while paused")
	if _, _, hp := fm.counts(); hp != 0 {
		t.Fatalf("paused zone received %d hosted writes, want 0", hp)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "www.example.com", "A")
	if st == nil || st.State != crd.RecordStatePending || st.Reason != "Pending: zone is paused" {
		t.Fatalf("A = %+v, want Pending: zone is paused", st)
	}
}

func TestSyncHostedPausedZoneReportsStatusWriteFailure(t *testing.T) {
	clock := &testClock{t: base}
	zone := hostedZone("example-com", hostedApex)
	zone.Spec.Paused = true
	h, fc, _ := newFaultHub(t, clock, map[string]managerapi.Manager{"zone": newFakeManager()},
		zone, gameSet("mc", aRec("www.example.com", "203.0.113.1")))
	fc.statusSetErr = errFault
	if _, err := h.syncHosted(t.Context(), hostedApex, false); !errors.Is(err, errFault) {
		t.Fatalf("sync error = %v, want the injected failure", err)
	}
}

// A refused write marks the records Pending; a serial the manager does not
// confirm fails the sync without a status change.
func TestSyncHostedManagerRefusalAndSerialMismatch(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(*flakyZoneManager)
		wantErr     string
		wantPending bool
	}{
		{"refused", func(m *flakyZoneManager) { m.putHostedErr = errFault }, "put hosted zone", true},
		{"serial mismatch", func(m *flakyZoneManager) { m.serialSkew = 1 }, "manager stored serial", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &testClock{t: base}
			zone := &flakyZoneManager{fakeManager: newFakeManager()}
			set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
			h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": zone}, hostedZone("example-com", hostedApex), set)
			tc.setup(zone)

			_, err := h.syncHosted(t.Context(), hostedApex, false)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("sync error = %v, want it to contain %q", err, tc.wantErr)
			}
			if got := getZone(t, c, "example-com").Status.Serial; got != 0 {
				t.Fatalf("zone serial after failed sync = %d, want 0", got)
			}
			if tc.wantPending {
				st := statusOf(getSet(t, c, "games", "mc").Status.Records, "www.example.com", "A")
				if st == nil || st.State != crd.RecordStatePending || !strings.HasPrefix(st.Reason, "Pending: zone manager not accepting content since ") {
					t.Fatalf("A = %+v, want Pending with the refusal time", st)
				}
			}
		})
	}
}

// A zone serial at the top of the 32-bit range cannot be advanced.
func TestSyncHostedRejectsSerialOutsideWireRange(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm},
		hostedZone("example-com", hostedApex), gameSet("mc", aRec("www.example.com", "203.0.113.1")))
	z := getZone(t, c, "example-com")
	z.Status.Serial = math.MaxUint32
	mustNoErr(t, c.Status().Update(ctx, z), "seed serial")

	_, err := h.syncHosted(ctx, hostedApex, false)
	if err == nil || !strings.Contains(err.Error(), "outside the wire range") {
		t.Fatalf("sync error = %v, want the wire range error", err)
	}
	if _, _, hp := fm.counts(); hp != 0 {
		t.Fatalf("hosted writes = %d, want 0", hp)
	}
}

func TestWireConversionsClampOutOfRangeValues(t *testing.T) {
	u := []struct {
		in   int64
		want uint32
	}{
		{-1, 0},
		{0, 0},
		{42, 42},
		{math.MaxUint32, math.MaxUint32},
		{math.MaxUint32 + 1, math.MaxUint32},
	}
	for _, tc := range u {
		if got := wireUint32(tc.in); got != tc.want {
			t.Fatalf("wireUint32(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	n := []struct {
		in   int64
		want int32
	}{
		{-5, 0},
		{7, 7},
		{math.MaxInt32 + 1, math.MaxInt32},
	}
	for _, tc := range n {
		if got := countInt32(int(tc.in)); got != tc.want {
			t.Fatalf("countInt32(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// contentEqual ignores the serial and reports every other difference.
func TestContentEqualIgnoresSerialAndFlagsEachDifference(t *testing.T) {
	mk := func() managerapi.HostedZone {
		return managerapi.HostedZone{
			SOA:     managerapi.SOA{MName: "ns1.example.com", RName: "hostmaster.example.com", Refresh: 3600},
			NS:      []string{"ns1.secondary.example.net"},
			Records: []managerapi.Record{{Name: "www.example.com", Type: "A", TTL: 300, Values: []string{"203.0.113.1"}}},
		}
	}
	cases := []struct {
		name   string
		mutate func(*managerapi.HostedZone)
		want   bool
	}{
		{"serial only", func(z *managerapi.HostedZone) { z.Serial = 99 }, true},
		{"soa", func(z *managerapi.HostedZone) { z.SOA.RName = "other.example.com" }, false},
		{"ns", func(z *managerapi.HostedZone) { z.NS = []string{"ns2.example.net"} }, false},
		{"record count", func(z *managerapi.HostedZone) { z.Records = nil }, false},
		{"record name", func(z *managerapi.HostedZone) { z.Records[0].Name = "api.example.com" }, false},
		{"record ttl", func(z *managerapi.HostedZone) { z.Records[0].TTL = 60 }, false},
		{"record values", func(z *managerapi.HostedZone) { z.Records[0].Values = []string{"203.0.113.2"} }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := mk()
			tc.mutate(&other)
			if got := contentEqual(mk(), other); got != tc.want {
				t.Fatalf("contentEqual = %v, want %v", got, tc.want)
			}
		})
	}
}
