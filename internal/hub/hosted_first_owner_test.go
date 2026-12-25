package hub

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// hostedValue returns the single value the fake zone manager serves for
// name/type in the hosted test zone, or "" when it serves none.
func hostedValue(fm *fakeManager, name, recordType string) string {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	for _, r := range fm.hosted[hostedApex].Records {
		if r.Name == name && r.Type == recordType && len(r.Values) == 1 {
			return r.Values[0]
		}
	}
	return ""
}

// The set that already holds a name keeps it, even when another set sorts
// before it by namespace and name and is older (spec 046, Edge Cases).
func TestBuildHostedHolderKeepsNameAgainstEarlierSet(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	holder := gameSet("victim", aRec("play.example.com", "203.0.113.1"))
	holder.Namespace = "zz"
	holder.CreationTimestamp = metav1.NewTime(base)
	holder.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "A", Zone: hostedApex,
		State: crd.RecordStatePublished, AppliedValues: []string{"203.0.113.1"}, LastAppliedTime: &applied,
	}}
	late := gameSet("aaa", aRec("play.example.com", "198.51.100.66"))
	late.Namespace = "aa"
	late.CreationTimestamp = metav1.NewTime(base.Add(-24 * time.Hour))

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*late, *holder}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the holder's address", recs)
	}
	st := statusOf(statuses[keyFor("zz", "victim")], "play.example.com", "A")
	if st == nil || st.State != crd.RecordStatePublished || st.LastAppliedTime == nil || !st.LastAppliedTime.Equal(&applied) {
		t.Fatalf("holder status = %+v, want Published with its last applied time", st)
	}
	st = statusOf(statuses[keyFor("aa", "aaa")], "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server victim" {
		t.Fatalf("later set status = %+v", st)
	}
}

// A holder whose record waits (paused zone, zone manager down) is still the
// holder. A record that waits without ever having been published is not.
func TestBuildHostedWaitingHolderKeepsName(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	holder := gameSet("victim", aRec("play.example.com", "203.0.113.1"))
	holder.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "A", Zone: hostedApex,
		State: crd.RecordStatePending, Reason: "Pending: zone is paused", LastAppliedTime: &applied,
	}}
	waiting := gameSet("aaa", aRec("play.example.com", "198.51.100.66"))
	waiting.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "A", Zone: hostedApex,
		State: crd.RecordStatePending, Reason: "Pending: zone is paused",
	}}

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*waiting, *holder}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the holder's address", recs)
	}
	st := statusOf(statuses[keyFor("games", "aaa")], "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server victim" {
		t.Fatalf("waiting set status = %+v", st)
	}
}

// A status entry of another zone, another name or another type, or a refused
// one, does not make a set the holder.
func TestBuildHostedUnrelatedStatusIsNotAHold(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	claimant := gameSet("zzz", aRec("play.example.com", "198.51.100.66"))
	claimant.Status.Records = []crd.RecordStatus{
		{Name: "play.example.com", Type: "A", Zone: "other.example", State: crd.RecordStatePublished, LastAppliedTime: &applied},
		{Name: "play.example.com", Type: "SRV", Zone: hostedApex, State: crd.RecordStatePublished, LastAppliedTime: &applied},
		{Name: "other.example.com", Type: "A", Zone: hostedApex, State: crd.RecordStatePublished, LastAppliedTime: &applied},
		{Name: "play.example.com", Type: "A", Zone: hostedApex, State: crd.RecordStateNotPublished, Reason: "Not published: name owned by server mc"},
	}
	first := gameSet("mc", aRec("play.example.com", "203.0.113.1"))

	recs, _ := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*claimant, *first}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the first set by name", recs)
	}
}

// A set that holds one address record of a name holds the name: it keeps it
// when it moves from an AAAA record to an A record.
func TestBuildHostedHolderOfOtherAddressTypeKeepsName(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	holder := gameSet("zzz", aRec("play.example.com", "203.0.113.1"))
	holder.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "AAAA", Zone: hostedApex,
		State: crd.RecordStatePublished, LastAppliedTime: &applied,
	}}
	other := gameSet("aaa", aRec("play.example.com", "198.51.100.66"))

	recs, _ := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*other, *holder}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the address of the set that held the name", recs)
	}
}

// When no set holds the name yet, the oldest set gets it.
func TestBuildHostedOldestSetWinsFreeName(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	older := gameSet("zzz", aRec("play.example.com", "203.0.113.1"))
	older.CreationTimestamp = metav1.NewTime(base)
	newer := gameSet("aaa", aRec("play.example.com", "198.51.100.66"))
	newer.CreationTimestamp = metav1.NewTime(base.Add(time.Hour))

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*newer, *older}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the older set's address", recs)
	}
	st := statusOf(statuses[keyFor("games", "aaa")], "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server zzz" {
		t.Fatalf("newer set status = %+v", st)
	}
}

// An Admin record still wins over a server that holds the name.
func TestBuildHostedAdminRecordWinsOverHolder(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	holder := gameSet("mc", aRec("play.example.com", "203.0.113.1"))
	holder.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "A", Zone: hostedApex,
		State: crd.RecordStatePublished, LastAppliedTime: &applied,
	}}
	admin := adminSet("site", hostedApex, aRec("play.example.com", "192.0.2.10"))

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*holder, *admin}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "192.0.2.10" {
		t.Fatalf("hosted records = %+v, want the admin record", recs)
	}
	st := statusOf(statuses[keyFor("games", "mc")], "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name is set by an admin record" {
		t.Fatalf("server status = %+v", st)
	}
}

// End to end: a server that publishes a name keeps it when a server whose name
// sorts first asks for it later, through a zone pause and a zone manager
// outage, and loses it only when it stops asking for it.
func TestHostedNameStaysWithFirstServer(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	victim := gameSet("victim", aRec("play.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), victim)
	mustNoErr(t, reconcileErr(h, "games", "victim"), "publish victim")

	taker := gameSet("aaa", aRec("play.example.com", "198.51.100.66"))
	taker.Namespace = "aa"
	mustNoErr(t, c.Create(ctx, taker), "create later set")
	check := func(step string) {
		t.Helper()
		if v := hostedValue(fm, "play.example.com", "A"); v != "203.0.113.1" {
			t.Fatalf("%s: play.example.com serves %q, want the first server's 203.0.113.1", step, v)
		}
	}

	mustNoErr(t, reconcileErr(h, "aa", "aaa"), "reconcile later set")
	check("later set added")
	st := statusOf(getSet(t, c, "aa", "aaa").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server victim" {
		t.Fatalf("later set status = %+v", st)
	}

	// Pause: every record waits. The holder must still be known afterwards.
	zone := getZone(t, c, "example-com")
	zone.Spec.Paused = true
	mustNoErr(t, c.Update(ctx, zone), "pause zone")
	mustNoErr(t, reconcileErr(h, "aa", "aaa"), "reconcile later set while paused")
	mustNoErr(t, reconcileErr(h, "games", "victim"), "reconcile victim while paused")
	zone = getZone(t, c, "example-com")
	zone.Spec.Paused = false
	mustNoErr(t, c.Update(ctx, zone), "resume zone")
	mustNoErr(t, reconcileErr(h, "aa", "aaa"), "reconcile later set after pause")
	check("after pause")

	// Zone manager outage with a content change waiting.
	fm.setDown(true)
	extra := gameSet("other", aRec("other.example.com", "203.0.113.9"))
	mustNoErr(t, c.Create(ctx, extra), "create unrelated set")
	if err := reconcileErr(h, "games", "other"); err == nil {
		t.Fatal("reconcile with the zone manager down returned no error")
	}
	_ = reconcileErr(h, "aa", "aaa")
	fm.setDown(false)
	mustNoErr(t, reconcileErr(h, "aa", "aaa"), "reconcile later set after outage")
	check("after outage")
	st = statusOf(getSet(t, c, "games", "victim").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStatePublished {
		t.Fatalf("victim status after outage = %+v, want Published", st)
	}

	// The first server gives the name up: the other one gets it.
	cur := getSet(t, c, "games", "victim")
	cur.Spec.Records = nil
	mustNoErr(t, c.Update(ctx, cur), "victim drops the name")
	mustNoErr(t, reconcileErr(h, "games", "victim"), "reconcile victim")
	if v := hostedValue(fm, "play.example.com", "A"); v != "198.51.100.66" {
		t.Fatalf("freed name serves %q, want 198.51.100.66", v)
	}
}

func aaaaRec(name, value string) crd.RecordSpec {
	return crd.RecordSpec{Name: name, Type: "AAAA", TTL: 300, Values: []string{value}}
}

// A server cannot add an AAAA record next to the A record another server holds.
func TestBuildHostedOtherAddressTypeStaysWithHolder(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	applied := metav1.NewTime(base)
	holder := gameSet("victim", aRec("play.example.com", "203.0.113.1"))
	holder.Status.Records = []crd.RecordStatus{{
		Name: "play.example.com", Type: "A", Zone: hostedApex,
		State: crd.RecordStatePublished, LastAppliedTime: &applied,
	}}
	taker := gameSet("aaa", aaaaRec("play.example.com", "2001:db8::66"))

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*taker, *holder}, "gameplane")
	if len(recs) != 1 || recs[0].Type != "A" || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want only the holder's A record", recs)
	}
	st := statusOf(statuses[keyFor("games", "aaa")], "play.example.com", "AAAA")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server victim" {
		t.Fatalf("AAAA status = %+v", st)
	}
}

// An admin's A record keeps a server from adding the AAAA record of that name,
// and two Admin record sets may still share a name.
func TestBuildHostedAdminNameBlocksServerAddressRecord(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	adminA := adminSet("site-v4", hostedApex, aRec("www.example.com", "192.0.2.10"))
	adminAAAA := adminSet("site-v6", hostedApex, aaaaRec("www.example.com", "2001:db8::10"))
	server := gameSet("mc",
		aaaaRec("www.example.com", "2001:db8::66"),
		srvRec("_minecraft._tcp.mc.example.com", "0 0 25565 mc.example.com."),
	)

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*server, *adminAAAA, *adminA}, "gameplane")
	if len(recs) != 3 {
		t.Fatalf("hosted records = %+v, want the SRV record and both admin records", recs)
	}
	for _, r := range recs {
		if r.Type == "AAAA" && r.Values[0] != "2001:db8::10" {
			t.Fatalf("AAAA record = %+v, want the admin's", r)
		}
	}
	st := statusOf(statuses[keyFor("games", "mc")], "www.example.com", "AAAA")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name is set by an admin record" {
		t.Fatalf("server AAAA status = %+v", st)
	}
	st = statusOf(statuses[keyFor("games", "mc")], "_minecraft._tcp.mc.example.com", "SRV")
	if st == nil || st.State != crd.RecordStatePublished {
		t.Fatalf("server SRV status = %+v, want Published", st)
	}
}

// Provider zones: the AAAA record of a name whose A record another server
// owns is not written.
func TestProviderOtherAddressTypeStaysWithOwner(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "other", testZone, "play.example.com", "A", "198.51.100.1")
	set := gameSet("mc", aaaaRec("play.example.com", "2001:db8::66"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "AAAA")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name owned by server other" {
		t.Fatalf("AAAA status = %+v", st)
	}
	if fm.has(testZone, "play.example.com", "AAAA") {
		t.Fatal("an AAAA record was written next to another server's A record")
	}
}

// A server that owns the A record of a name may add its AAAA record.
func TestProviderOwnerAddsOtherAddressType(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc", aRec("play.example.com", "203.0.113.7"), aaaaRec("play.example.com", "2001:db8::7"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")

	for _, typ := range []string{"A", "AAAA"} {
		st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", typ)
		if st == nil || st.State != crd.RecordStatePublished {
			t.Fatalf("%s status = %+v, want Published", typ, st)
		}
	}
}
