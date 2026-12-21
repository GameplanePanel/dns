package hub

import (
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// The last record of a set in a hosted zone leaves the zone content as soon as
// it leaves the spec, and its status entry goes with it.
func TestLastRecordRemovedFromHostedZoneIsNoLongerServed(t *testing.T) {
	fm := newFakeManager()
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"zone": fm},
		hostedZone("example-com", hostedApex), gameSet("mc", aRec("www.example.com", "203.0.113.1")))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = nil
	mustNoErr(t, c.Update(t.Context(), cur), "drop the record")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile after the drop")

	if recs := fm.hosted[hostedApex].Records; len(recs) != 0 {
		t.Fatalf("hosted records after the drop = %+v, want none", recs)
	}
	if recs := getSet(t, c, "games", "mc").Status.Records; len(recs) != 0 {
		t.Fatalf("status after the drop: %s", describe(recs))
	}
}

// A record that now routes to another zone, still under the same name, leaves
// the hosted zone that served it before.
func TestRecordRoutedToAnotherZoneLeavesItsHostedZone(t *testing.T) {
	zone, provider := newFakeManager(), newFakeManager()
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"zone": zone, "rfc2136": provider},
		hostedZone("example-com", hostedApex), gameSet("mc", aRec("mc.play.example.com", "203.0.113.1")))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish in the hosted zone")

	mustNoErr(t, c.Create(t.Context(), providerZone("play-example-com", "play.example.com")), "connect the closer zone")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile with the closer zone")

	if recs := zone.hosted[hostedApex].Records; len(recs) != 0 {
		t.Fatalf("records left in the hosted zone = %+v, want none", recs)
	}
	recs := getSet(t, c, "games", "mc").Status.Records
	if len(recs) != 1 || recs[0].Zone != "play.example.com" || recs[0].State != crd.RecordStatePublished {
		t.Fatalf("status = %+v, want one entry, Published in play.example.com", recs)
	}
}

// Records of one set in two hosted zones both get the outcome of their zone.
func TestSetWithRecordsInTwoHostedZonesIsPublishedInBoth(t *testing.T) {
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"zone": newFakeManager()},
		hostedZone("example-com", hostedApex), hostedZone("other-example", "other.example"),
		gameSet("mc", aRec("www.example.com", "203.0.113.1"), aRec("www.other.example", "203.0.113.1")))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	recs := getSet(t, c, "games", "mc").Status.Records
	for _, name := range []string{"www.example.com", "www.other.example"} {
		if st := statusOf(recs, name, "A"); st == nil || st.State != crd.RecordStatePublished {
			t.Fatalf("%s is not Published: %s", name, describe(recs))
		}
	}
}
