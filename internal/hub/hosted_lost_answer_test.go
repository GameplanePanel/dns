package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/zone"
)

// lossyZoneManager stores hosted content under the real store's serial rules.
// While loseAnswers is set it stores the content and then fails the call, as a
// timeout after the write does.
type lossyZoneManager struct {
	*fakeManager
	store       *zone.Store
	loseAnswers bool
}

func (m *lossyZoneManager) PutHosted(_ context.Context, apex string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	if _, err := m.store.Put(apex, content); err != nil {
		return managerapi.HostedResponse{}, err
	}
	if m.loseAnswers {
		return managerapi.HostedResponse{}, errTransport
	}
	return managerapi.HostedResponse{Serial: content.Serial}, nil
}

// served returns the address and content the zone manager holds.
func (m *lossyZoneManager) served(t *testing.T) (string, managerapi.HostedZone) {
	t.Helper()
	hz, ok := m.store.Get(hostedApex)
	if !ok || len(hz.Records) != 1 {
		t.Fatalf("stored content = %+v, want one record", hz)
	}
	return hz.Records[0].Values[0], hz
}

const (
	addrBefore = "203.0.113.1"
	addrLost   = "203.0.113.2"
	addrAfter  = "203.0.113.3"
)

// lostAnswerFixture publishes addrBefore, then stores addrLost without the hub
// getting the answer.
func lostAnswerFixture(t *testing.T) (*Hub, client.Client, *lossyZoneManager) {
	t.Helper()
	m := &lossyZoneManager{fakeManager: newFakeManager(), store: zone.NewStore()}
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"zone": m},
		hostedZone("example-com", hostedApex), gameSet("mc", aRec("www.example.com", addrBefore)))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

	m.loseAnswers = true
	setAddress(t, c, addrLost)
	if err := reconcileErr(h, "games", "mc"); !errors.Is(err, errTransport) {
		t.Fatalf("reconcile error = %v, want the lost answer", err)
	}
	m.loseAnswers = false
	return h, c, m
}

// setAddress points the set's only record at addr.
func setAddress(t *testing.T, c client.Client, addr string) {
	t.Helper()
	cur := getSet(t, c, "games", "mc")
	cur.Spec.Records = []crd.RecordSpec{aRec("www.example.com", addr)}
	mustNoErr(t, c.Update(t.Context(), cur), "change the address")
}

// After a lost answer, a further change and a change back both reach the zone
// manager, under a higher serial and without a journal, and later changes
// extend a new journal.
func TestContentAfterALostAnswerGetsAHigherSerial(t *testing.T) {
	cases := []struct{ name, addr string }{
		{"new content", addrAfter},
		{"back to the content before", addrBefore},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, c, m := lostAnswerFixture(t)
			_, lost := m.served(t)

			setAddress(t, c, tc.addr)
			mustNoErr(t, reconcileErr(h, "games", "mc"), "reconcile after the lost answer")
			addr, hz := m.served(t)
			if addr != tc.addr || hz.Serial <= lost.Serial {
				t.Fatalf("served %s at serial %d, want %s above serial %d", addr, hz.Serial, tc.addr, lost.Serial)
			}
			if len(hz.Journal) != 0 {
				t.Fatalf("journal = %+v, want none: the previous content is not certain", hz.Journal)
			}
			if s := getZone(t, c, "example-com").Status.Serial; s != int64(hz.Serial) {
				t.Fatalf("status serial = %d, want %d", s, hz.Serial)
			}

			setAddress(t, c, "203.0.113.9")
			mustNoErr(t, reconcileErr(h, "games", "mc"), "next change")
			if _, next := m.served(t); len(next.Journal) != 1 {
				t.Fatalf("journal after the next change = %+v, want one entry", next.Journal)
			}
		})
	}
}

// The same content is sent again as it was, so retries do not use up serials.
func TestSameContentAfterALostAnswerKeepsItsSerial(t *testing.T) {
	h, c, m := lostAnswerFixture(t)
	_, lost := m.served(t)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "retry")

	addr, hz := m.served(t)
	if addr != addrLost || hz.Serial != lost.Serial || len(hz.Journal) != 1 {
		t.Fatalf("served %s at serial %d with %d journal entries, want %s at %d with 1", addr, hz.Serial, len(hz.Journal), addrLost, lost.Serial)
	}
	if s := getZone(t, c, "example-com").Status.Serial; s != int64(lost.Serial) {
		t.Fatalf("status serial = %d, want %d", s, lost.Serial)
	}
}

// A recovery after a lost answer sends the current content, because the zone
// manager refuses the older serial of the last confirmed one.
func TestRecoveryAfterALostAnswerSendsTheCurrentContent(t *testing.T) {
	h, c, m := lostAnswerFixture(t)
	setAddress(t, c, addrAfter)
	mustNoErr(t, h.recoverManager(t.Context(), "zone"), "recovery")
	if addr, _ := m.served(t); addr != addrAfter {
		t.Fatalf("served %s after recovery, want %s", addr, addrAfter)
	}
}

// A sync sends nothing for a paused zone, so a recovery sends the content whose
// answer was lost, and a zone manager that restarted serves the zone again.
func TestRecoveryOfAPausedZoneResendsTheLostContent(t *testing.T) {
	ctx := t.Context()
	h, c, m := lostAnswerFixture(t)
	_, lost := m.served(t)
	z := getZone(t, c, "example-com")
	z.Spec.Paused = true
	mustNoErr(t, c.Update(ctx, z), "pause the zone")
	setAddress(t, c, addrAfter)

	m.store = zone.NewStore() // the zone manager restarted
	mustNoErr(t, h.recoverManager(ctx, "zone"), "recovery")
	if addr, hz := m.served(t); addr != addrLost || hz.Serial != lost.Serial {
		t.Fatalf("served %s at serial %d, want %s at %d", addr, hz.Serial, addrLost, lost.Serial)
	}
	if _, unsure := h.getUnconfirmed(hostedApex); unsure {
		t.Fatal("the accepted content is still marked as unconfirmed")
	}
	if memo, _ := h.getMemo(hostedApex); memo.last.Serial != lost.Serial {
		t.Fatalf("remembered serial = %d, want %d", memo.last.Serial, lost.Serial)
	}
}

// A hub that stopped before it got an answer does not know the content the
// zone manager stored. The next hub skips the serial of that content.
func TestNewHubSkipsTheSerialOfALostAnswer(t *testing.T) {
	cases := []struct {
		name    string
		advance time.Duration
	}{
		{"same day", 0},
		{"lost content was the first of a new day", 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &testClock{t: base}
			m := &lossyZoneManager{fakeManager: newFakeManager(), store: zone.NewStore()}
			mgrs := map[string]managerapi.Manager{"zone": m}
			h, c := newTestHub(t, clock, mgrs, hostedZone("example-com", hostedApex),
				gameSet("mc", aRec("www.example.com", addrBefore)))
			mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")

			clock.t = clock.t.Add(tc.advance)
			m.loseAnswers = true
			setAddress(t, c, addrLost)
			if err := reconcileErr(h, "games", "mc"); !errors.Is(err, errTransport) {
				t.Fatalf("reconcile error = %v, want the lost answer", err)
			}
			m.loseAnswers = false
			_, lost := m.served(t)

			restarted, err := New(Options{Client: c, Namespace: "gameplane", ClusterID: "c1", Managers: mgrs, Now: clock.now})
			mustNoErr(t, err, "start a new hub")
			setAddress(t, c, addrAfter)
			mustNoErr(t, reconcileErr(restarted, "games", "mc"), "first sync of the new hub")
			if addr, hz := m.served(t); addr != addrAfter || hz.Serial != lost.Serial+1 {
				t.Fatalf("served %s at serial %d, want %s at %d", addr, hz.Serial, addrAfter, lost.Serial+1)
			}
		})
	}
}

// A hosted zone removed and connected again continues above the serial the
// zone manager still holds.
func TestReconnectedHostedZoneContinuesItsSerial(t *testing.T) {
	ctx := t.Context()
	m := &lossyZoneManager{fakeManager: newFakeManager(), store: zone.NewStore()}
	clock := &testClock{t: base}
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"zone": m},
		hostedZone("example-com", hostedApex), gameSet("mc", aRec("www.example.com", addrBefore)))
	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	removeZone(t, h, c)
	dropped, _ := m.store.Get(hostedApex)

	clock.t = clock.t.Add(time.Minute)
	mustNoErr(t, c.Create(ctx, hostedZone("example-com", hostedApex)), "connect the zone again")
	_, err := h.ReconcileZone(ctx, "example-com")
	mustNoErr(t, err, "reconcile the zone connected again")
	if addr, hz := m.served(t); addr != addrBefore || hz.Serial <= dropped.Serial {
		t.Fatalf("served %s at serial %d, want %s above %d", addr, hz.Serial, addrBefore, dropped.Serial)
	}
}
