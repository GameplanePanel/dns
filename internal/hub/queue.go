package hub

import (
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// lockZone serialises provider work for one zone. The returned func unlocks it.
func (h *Hub) lockZone(zone string) func() {
	h.mu.Lock()
	l, ok := h.zoneLocks[zone]
	if !ok {
		l = &sync.Mutex{}
		h.zoneLocks[zone] = l
	}
	h.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// gate is the backoff state of one zone's manager calls.
type gate struct {
	failures int
	since    time.Time
	next     time.Time
	// write is set when a write failed. A read that works says nothing about
	// writes, so only a write that works closes such a gate.
	write bool
}

// fail counts one more failure at now and opens the backoff window. The window
// honours RetryAfterSeconds from the manager and is capped. A failure long
// after the last window ended is a new outage and starts from the beginning.
func (g *gate) fail(now time.Time, err error, write bool) {
	if !g.next.IsZero() && now.Sub(g.next) > gateForget {
		*g = gate{}
	}
	g.failures++
	g.write = g.write || write
	if g.since.IsZero() {
		g.since = now
	}
	d := backoff(g.failures)
	var me *managerapi.Error
	if errors.As(err, &me) {
		d = max(d, time.Duration(me.RetryAfterSeconds)*time.Second)
	}
	g.next = now.Add(min(d, backoffCap))
}

// recordKey names one record of one owner in a provider zone.
type recordKey struct {
	zone string
	ref  ownerRef
	rec  string
}

func recordKeyOf(zone string, ref ownerRef, name, recordType string) recordKey {
	return recordKey{zone: zone, ref: ref, rec: recKey(name, recordType)}
}

// recordGate is the backoff state of one record whose write the provider
// refused. It holds only for the content that was refused (want), so a
// corrected record is sent at once.
type recordGate struct {
	gate
	want string
}

// withdrawal is the recordGate.want of a record being removed.
const withdrawal = "withdraw"

// zoneWide reports whether a failed write says that the whole zone cannot be
// written, and not only the record that was sent.
func zoneWide(err error) bool {
	if isUnreachable(err) {
		return true
	}
	switch managerCode(err) {
	case managerapi.CodeCredentialsRejected, managerapi.CodeZoneNotFound,
		managerapi.CodeNoWritePermission, managerapi.CodeRateLimited:
		return true
	default:
		return false
	}
}

// noteWriteFailure records a failed write of want at k. A failure of the whole
// zone holds back the zone; any other one holds back this record only, so one
// record the provider refuses does not stop the records of other servers.
func (h *Hub) noteWriteFailure(k recordKey, want string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if zoneWide(err) {
		h.gateOf(k.zone).fail(h.now(), err, true)
		return
	}
	g, ok := h.recordGates[k]
	if !ok || g.want != want {
		g = &recordGate{want: want}
		h.recordGates[k] = g
	}
	g.fail(h.now(), err, true)
}

// noteWriteSuccess closes the backoff windows of the zone and of record k.
func (h *Hub) noteWriteSuccess(k recordKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.gates, k.zone)
	delete(h.recordGates, k)
}

// forgetRecord drops the backoff of a record that is settled.
func (h *Hub) forgetRecord(k recordKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.recordGates, k)
}

// forgetRecords drops the backoff of every record that match selects.
func (h *Hub) forgetRecords(match func(recordKey) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.recordGates, func(k recordKey, _ *recordGate) bool { return match(k) })
}

// recordBlocked reports whether writing want at k is inside its backoff window.
func (h *Hub) recordBlocked(k recordKey, want string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, ok := h.recordGates[k]
	return ok && g.want == want && g.next.After(h.now())
}

// recordWait returns how long the backoff windows of record k and of its zone
// still last (zero when both are closed).
func (h *Hub) recordWait(k recordKey) time.Duration {
	left, _ := h.blocked(k.zone)
	h.mu.Lock()
	defer h.mu.Unlock()
	if g, ok := h.recordGates[k]; ok {
		left = max(left, g.next.Sub(h.now()))
	}
	return max(left, 0)
}

// recordPendingSince returns when record k or its zone started failing,
// whichever is earlier (zero when both are healthy).
func (h *Hub) recordPendingSince(k recordKey) time.Time {
	since := h.pendingSince(k.zone)
	h.mu.Lock()
	defer h.mu.Unlock()
	if g, ok := h.recordGates[k]; ok && (since.IsZero() || g.since.Before(since)) {
		since = g.since
	}
	return since
}

// gateOf returns the gate of zone and makes it when there is none. The caller
// holds h.mu.
func (h *Hub) gateOf(zone string) *gate {
	g, ok := h.gates[zone]
	if !ok {
		g = &gate{}
		h.gates[zone] = g
	}
	return g
}

// countGate names the gate of zone's owned record count. It is apart from the
// zone's own gate, because a failed count says nothing about the records and
// must not hold back their writes. No domain name contains the separator.
func countGate(zone string) string { return "count|" + zone }

// blocked reports whether zone is inside its backoff window, and how long it
// has left.
func (h *Hub) blocked(zone string) (time.Duration, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, ok := h.gates[zone]
	if !ok {
		return 0, false
	}
	left := g.next.Sub(h.now())
	return left, left > 0
}

// pendingSince returns when the zone started failing (zero when it is healthy).
func (h *Hub) pendingSince(zone string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g, ok := h.gates[zone]; ok {
		return g.since
	}
	return time.Time{}
}

// noteFailure records a failed manager call that was not a record write, and
// opens the zone's backoff window.
func (h *Hub) noteFailure(zone string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gateOf(zone).fail(h.now(), err, false)
}

// noteReadSuccess closes the zone's backoff window unless a write opened it.
func (h *Hub) noteReadSuccess(zone string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g, ok := h.gates[zone]; ok && !g.write {
		delete(h.gates, zone)
	}
}

// noteSuccess closes the zone's backoff window.
func (h *Hub) noteSuccess(zone string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.gates, zone)
}

// backoff returns the delay after the n-th consecutive failure: 5 s doubling up
// to the 5 min cap.
func backoff(n int) time.Duration {
	d := backoffBase
	for i := 1; i < n && d < backoffCap; i++ {
		d *= 2
	}
	if d > backoffCap {
		d = backoffCap
	}
	return d
}
