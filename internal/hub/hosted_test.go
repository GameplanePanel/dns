package hub

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const hostedApex = "example.com"

func TestHostedSerialIsMonotonicAcrossDatesAndClockSkew(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)

	mustNoErr(t, reconcileErr(h, "games", "mc"), "first publish")
	if s := getZone(t, c, "example-com").Status.Serial; s != 2026112901 {
		t.Fatalf("first serial = %d, want 2026112901", s)
	}

	// Same day, new content: the serial moves by one.
	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", "203.0.113.2")}
	mustNoErr(t, c.Update(ctx, cur), "change record")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "second publish")
	if s := getZone(t, c, "example-com").Status.Serial; s != 2026112902 {
		t.Fatalf("same-day serial = %d, want 2026112902", s)
	}

	// The clock goes back: the serial still grows.
	clock.t = time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC)
	cur = getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", "203.0.113.3")}
	mustNoErr(t, c.Update(ctx, cur), "change again")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "third publish")
	if s := getZone(t, c, "example-com").Status.Serial; s != 2026112903 {
		t.Fatalf("serial after clock went back = %d, want 2026112903", s)
	}
	if got := fm.hosted[hostedApex].Serial; got != 2026112903 {
		t.Fatalf("manager serial = %d, want 2026112903", got)
	}
}

func TestHostedNoChangeSendsNothing(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, _ := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)

	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	_, _, before := fm.counts()
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish again")
	if _, _, after := fm.counts(); after != before {
		t.Fatalf("unchanged content was sent %d more times", after-before)
	}
}

func TestHostedJournalIsBoundedAtTwenty(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)

	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	for i := 0; i < 25; i++ {
		cur := getSet(t, c, "games", "mc")
		cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", fmt.Sprintf("203.0.113.%d", i+2))}
		mustNoErr(t, c.Update(ctx, cur), "update")
		if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
			t.Fatalf("sync %d: %v", i, err)
		}
	}
	z := getZone(t, c, "example-com")
	if len(z.Status.Journal) != maxJournal {
		t.Fatalf("journal length = %d, want %d", len(z.Status.Journal), maxJournal)
	}
	last := z.Status.Journal[len(z.Status.Journal)-1]
	if last.Serial != z.Status.Serial {
		t.Fatalf("last journal serial = %d, zone serial = %d", last.Serial, z.Status.Serial)
	}
	for i := 1; i < len(z.Status.Journal); i++ {
		if z.Status.Journal[i].Serial <= z.Status.Journal[i-1].Serial {
			t.Fatal("journal serials are not increasing")
		}
	}
	if len(last.Added) != 1 || len(last.Removed) != 1 {
		t.Fatalf("journal entry changes = +%d -%d, want +1 -1", len(last.Added), len(last.Removed))
	}
}

func TestHostedAdminRecordWinsOverGameServer(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	admin := adminSet("admin-www", hostedApex, aRec("www.example.com", "198.51.100.9"))
	game := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), admin, game)

	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	content := fm.hosted[hostedApex]
	if len(content.Records) != 1 || content.Records[0].Values[0] != "198.51.100.9" {
		t.Fatalf("hosted records = %+v, want only the admin record", content.Records)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "www.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: name is set by an admin record" {
		t.Fatalf("game record status = %+v", st)
	}
}

func TestHostedRecordsReachTheZoneContent(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	set := gameSet("mc",
		aRec("www.example.com", "203.0.113.1"),
		srvRec("_minecraft._tcp.www.example.com", "0 0 25565 www.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	content := fm.hosted[hostedApex]
	if content.SOA.MName != "ns1.example.com" || len(content.NS) != 1 || content.Serial == 0 {
		t.Fatalf("content header = %+v", content)
	}
	if len(content.Records) != 2 {
		t.Fatalf("records = %+v, want A and SRV", content.Records)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "www.example.com", "A")
	if st == nil || st.State != crd.RecordStatePublished {
		t.Fatalf("A status = %+v, want Published", st)
	}
	if z := getZone(t, c, "example-com"); z.Status.State != crd.Connected || z.Status.OwnedRecords != 2 {
		t.Fatalf("zone status = %+v", z.Status)
	}
}

func TestHostedContentIsResentWithSameSerialOnRecovery(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	set := gameSet("mc", aRec("www.example.com", "203.0.113.1"))
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), set)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	serial := getZone(t, c, "example-com").Status.Serial
	_, _, before := fm.counts()

	// The zone manager goes down past the grace period, then answers again:
	// the hub sends the same content with the same serial.
	fm.setDown(true)
	mustNoErr(t, h.CheckHealth(context.Background()), "first failed health check")
	clock.t = clock.t.Add(3 * time.Minute)
	mustNoErr(t, h.CheckHealth(context.Background()), "failed health check after grace")
	fm.setDown(false)
	mustNoErr(t, h.CheckHealth(context.Background()), "health after recovery")

	if _, _, after := fm.counts(); after != before+1 {
		t.Fatalf("hosted content sent %d times on recovery, want 1", after-before)
	}
	if got := fm.hosted[hostedApex].Serial; int64(got) != serial {
		t.Fatalf("serial sent on recovery = %d, want %d", got, serial)
	}
}

func TestHostedAdminSetOutsideReleaseNamespaceIsRefused(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	stray := adminSet("stray", hostedApex, aRec("www.example.com", "198.51.100.9"))
	stray.Namespace = "games"
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex), stray)

	if _, err := h.syncHosted(ctx, hostedApex, false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if content := fm.hosted[hostedApex]; len(content.Records) != 0 {
		t.Fatalf("hosted records = %+v, want none", content.Records)
	}
	st := statusOf(getSet(t, c, "games", "stray").Status.Records, "www.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != "Not published: Admin record sets must be in the release namespace" {
		t.Fatalf("stray admin record status = %+v", st)
	}
}

// A hosted zone reaches its zone manager when it is connected, before any
// record set routes to it, although its object name is not its domain.
func TestHostedZoneIsSentOnConnectWithoutRecordSets(t *testing.T) {
	ctx := context.Background()
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	fm := newFakeManager()
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": fm}, hostedZone("example-com", hostedApex))

	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if s := getZone(t, c, "example-com").Status.Serial; s != 2026112901 {
		t.Fatalf("zone serial = %d, want 2026112901", s)
	}
	if got := fm.hosted[hostedApex].Serial; got != 2026112901 {
		t.Fatalf("manager serial = %d, want 2026112901", got)
	}
}
