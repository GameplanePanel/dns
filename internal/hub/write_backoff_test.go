package hub

import (
	"context"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// refusingManager reads like fakeManager and fails the writes of the names in
// putErr, or of every name when putErr has the key "*".
type refusingManager struct {
	*fakeManager
	putErr   map[string]error
	attempts map[string]int
}

func newRefusingManager(putErr map[string]error) *refusingManager {
	return &refusingManager{fakeManager: newFakeManager(), putErr: putErr, attempts: map[string]int{}}
}

func (m *refusingManager) PutRecord(ctx context.Context, zone string, req managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	m.attempts[req.Record.Name]++
	for _, name := range []string{req.Record.Name, "*"} {
		if err := m.putErr[name]; err != nil {
			return managerapi.PutRecordResponse{}, err
		}
	}
	return m.fakeManager.PutRecord(ctx, zone, req)
}

// A write that keeps failing is retried on a growing backoff, although every
// read in between works, and the reason keeps the time the failures started.
func TestFailedWritesBackOffWhileReadsWork(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"record refused", &managerapi.Error{Code: managerapi.CodeProviderError, Message: "refused"}},
		{"zone not writable", &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "read only"}},
		{"manager unreachable", errTransport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := &testClock{t: base}
			m := newRefusingManager(map[string]error{"*": tc.err})
			h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": m},
				providerZone("example-com", testZone), gameSet("mc", aRec("play.example.com", "203.0.113.7")))

			for i, want := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
				res, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
				mustNoErr(t, err, "reconcile")
				if res.RequeueAfter != want {
					t.Fatalf("retry %d after %s, want %s", i+1, res.RequeueAfter, want)
				}
				if m.attempts["play.example.com"] != i+1 {
					t.Fatalf("writes = %d, want %d", m.attempts["play.example.com"], i+1)
				}
				clock.t = clock.t.Add(res.RequeueAfter)
			}
			st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
			if st == nil || st.State != crd.RecordStatePending || st.Reason != "Pending: provider not accepting changes since 2026-11-29T10:00:00Z" {
				t.Fatalf("status = %+v", st)
			}

			m.putErr = nil
			res, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
			mustNoErr(t, err, "reconcile after recovery")
			if res.RequeueAfter != 0 || !m.has(testZone, "play.example.com", "A") {
				t.Fatalf("record not published after recovery (requeue %s)", res.RequeueAfter)
			}
		})
	}
}

// One record the provider refuses holds back neither the records of other
// servers in the zone, nor its own corrected content.
func TestRefusedRecordDoesNotHoldBackTheZone(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	m := newRefusingManager(map[string]error{
		"bad.example.com": &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "refused"},
	})
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": m}, providerZone("example-com", testZone),
		gameSet("bad", aRec("bad.example.com", "203.0.113.1")), gameSet("good", aRec("good.example.com", "203.0.113.2")))

	mustNoErr(t, reconcileErr(h, "games", "bad"), "reconcile bad")
	mustNoErr(t, reconcileErr(h, "games", "good"), "reconcile good")
	if !m.has(testZone, "good.example.com", "A") {
		t.Fatal("a refused record held back another server's record")
	}
	mustNoErr(t, reconcileErr(h, "games", "bad"), "reconcile bad inside its window")
	if m.attempts["bad.example.com"] != 1 {
		t.Fatalf("writes inside the window = %d, want 1", m.attempts["bad.example.com"])
	}

	m.putErr = nil
	cur := getSet(t, c, "games", "bad")
	cur.Spec.Records = []crd.RecordSpec{aRec("bad.example.com", "203.0.113.3")}
	mustNoErr(t, c.Update(ctx, cur), "correct the record")
	mustNoErr(t, reconcileErr(h, "games", "bad"), "reconcile corrected")
	if !m.has(testZone, "bad.example.com", "A") {
		t.Fatal("the corrected record waited for the window of the refused one")
	}
}

// A provider that spells an IPv6 address differently still holds the record:
// it is not written again, and the status shows the wanted spelling.
func TestSameAddressInAnotherSpellingIsNotRewritten(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "AAAA", "2001:0DB8:0:0::0007")
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), gameSet("mc", aaaaRec("play.example.com", "2001:DB8:0::7")))
	puts, _, _ := fm.counts()

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")
	if after, _, _ := fm.counts(); after != puts {
		t.Fatalf("the record was written %d more times", after-puts)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "AAAA")
	if st == nil || st.State != crd.RecordStatePublished || len(st.AppliedValues) != 1 || st.AppliedValues[0] != "2001:db8::7" {
		t.Fatalf("status = %+v", st)
	}
}

// An address that does not fit its record type is refused by the hub: nothing
// is sent to the provider.
func TestInvalidAddressIsNotSentToTheProvider(t *testing.T) {
	ctx := t.Context()
	fm := newFakeManager()
	h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"rfc2136": fm},
		providerZone("example-com", testZone), gameSet("mc", aRec("play.example.com", "2001:db8::7")))

	_, err := h.ReconcileRecordSet(ctx, keyFor("games", "mc"))
	mustNoErr(t, err, "reconcile")
	if puts, _, _ := fm.counts(); puts != 0 {
		t.Fatalf("writes = %d, want 0", puts)
	}
	st := statusOf(getSet(t, c, "games", "mc").Status.Records, "play.example.com", "A")
	if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != `Not published: "2001:db8::7" is not a valid address for an A record` {
		t.Fatalf("status = %+v", st)
	}
}

func TestCanonicalAddress(t *testing.T) {
	cases := []struct {
		typ, in, want string
		ok            bool
	}{
		{"A", "192.0.2.1", "192.0.2.1", true},
		{"A", " ::ffff:192.0.2.1 ", "192.0.2.1", true},
		{"A", "2001:db8::1", "", false},
		{"A", "play.example.com", "", false},
		{"AAAA", "2001:0DB8::0001", "2001:db8::1", true},
		{"AAAA", "192.0.2.1", "", false},
		{"AAAA", "fe80::1%eth0", "", false},
	}
	for _, tc := range cases {
		if got, ok := canonicalAddress(tc.typ, tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("canonicalAddress(%s, %q) = %q, %v; want %q, %v", tc.typ, tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// A failure long after the last window ended is a new outage.
func TestGateForgetsAnOldOutage(t *testing.T) {
	var g gate
	g.fail(base, errTransport, true)
	g.fail(base.Add(5*time.Second), errTransport, true)
	later := base.Add(2 * gateForget)
	g.fail(later, errTransport, false)
	if g.failures != 1 || g.write || !g.since.Equal(later) {
		t.Fatalf("gate = %+v, want a fresh outage", g)
	}
}
