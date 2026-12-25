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
		{Name: "play.example.com", Type: "AAAA", Zone: hostedApex, State: crd.RecordStatePublished, LastAppliedTime: &applied},
		{Name: "other.example.com", Type: "A", Zone: hostedApex, State: crd.RecordStatePublished, LastAppliedTime: &applied},
		{Name: "play.example.com", Type: "A", Zone: hostedApex, State: crd.RecordStateNotPublished, Reason: "Not published: name owned by server mc"},
	}
	first := gameSet("mc", aRec("play.example.com", "203.0.113.1"))

	recs, _ := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*claimant, *first}, "gameplane")
	if len(recs) != 1 || recs[0].Values[0] != "203.0.113.1" {
		t.Fatalf("hosted records = %+v, want the first set by name", recs)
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
