package hub

import (
	"errors"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
)

func TestPatchSetRecordsReportsReadAndWriteFailures(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, fc, _ := newFaultHub(t, clock, nil, gameSet("mc", aRec("play.example.com", "203.0.113.7")))
	key := keyFor("games", "mc")
	recs := []crd.RecordStatus{{Name: "play.example.com", Type: "A", State: crd.RecordStatePublished}}

	// A set that is gone is not an error.
	mustNoErr(t, h.patchSetRecords(ctx, keyFor("games", "missing"), recs), "missing set")

	fc.getSetErr = errFault
	if err := h.patchSetRecords(ctx, key, recs); !errors.Is(err, errFault) {
		t.Fatalf("get failure = %v, want the injected failure", err)
	}
	resetFaults(fc)
	fc.statusSetErr = errFault
	if err := h.patchSetRecords(ctx, key, recs); !errors.Is(err, errFault) {
		t.Fatalf("status patch failure = %v, want the injected failure", err)
	}
}

func TestSetRecordStateChangesOnlyTheNamedEntry(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	srvName := "_minecraft._tcp.play.example.com"
	set := gameSet("mc",
		aRec("play.example.com", "203.0.113.7"),
		srvRec(srvName, "0 0 25565 play.example.com."),
	)
	h, fc, c := newFaultHub(t, clock, nil, set)
	key := keyFor("games", "mc")
	mustNoErr(t, h.patchSetRecords(ctx, key, []crd.RecordStatus{
		{Name: "play.example.com", Type: "A", State: crd.RecordStatePublished, AppliedValues: []string{"203.0.113.7"}},
		{Name: srvName, Type: "SRV", State: crd.RecordStatePublished},
	}), "seed status")

	mustNoErr(t, h.setRecordState(ctx, key, srvName, "SRV", crd.RecordStateNotPublished, "Not published: gone"), "mark SRV")
	recs := getSet(t, c, "games", "mc").Status.Records
	srv := statusOf(recs, srvName, "SRV")
	if srv == nil || srv.State != crd.RecordStateNotPublished || srv.Reason != "Not published: gone" {
		t.Fatalf("SRV = %+v", srv)
	}
	a := statusOf(recs, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePublished || len(a.AppliedValues) != 1 {
		t.Fatalf("A = %+v, want it untouched", a)
	}

	// An empty state means Published, and the applied values are cleared.
	mustNoErr(t, h.setRecordState(ctx, key, "play.example.com", "A", "", "re-applied"), "default state")
	a = statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if a == nil || a.State != crd.RecordStatePublished || a.Reason != "re-applied" || a.AppliedValues != nil {
		t.Fatalf("A after default state = %+v", a)
	}

	mustNoErr(t, h.setRecordState(ctx, keyFor("games", "missing"), "x", "A", "", ""), "missing set")

	fc.getSetErr = errFault
	if err := h.setRecordState(ctx, key, "play.example.com", "A", "", ""); !errors.Is(err, errFault) {
		t.Fatalf("get failure = %v, want the injected failure", err)
	}
}

func TestPatchZoneStatusReportsFailuresAndSkipsMissingZone(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	h, fc, c := newFaultHub(t, clock, nil, providerZone("example-com", testZone))
	mark := func(s *crd.DNSZoneStatus) { s.Message = "probe" }

	mustNoErr(t, h.patchZoneStatus(ctx, "no-such-zone", mark), "missing zone")

	fc.getZoneErr = errFault
	if err := h.patchZoneStatus(ctx, "example-com", mark); !errors.Is(err, errFault) {
		t.Fatalf("get failure = %v, want the injected failure", err)
	}
	resetFaults(fc)
	fc.statusZoneErr = errFault
	if err := h.patchZoneStatus(ctx, "example-com", mark); !errors.Is(err, errFault) {
		t.Fatalf("status patch failure = %v, want the injected failure", err)
	}
	resetFaults(fc)
	mustNoErr(t, h.patchZoneStatus(ctx, "example-com", mark), "patch")
	if msg := getZone(t, c, "example-com").Status.Message; msg != "probe" {
		t.Fatalf("zone message = %q, want probe", msg)
	}
}
