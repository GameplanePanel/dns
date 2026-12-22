package hub

import (
	"errors"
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

// noteFailure records a failed manager call and opens the zone's backoff
// window. The window honours RetryAfterSeconds from the manager and is capped.
func (h *Hub) noteFailure(zone string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	g, ok := h.gates[zone]
	if !ok {
		g = &gate{}
		h.gates[zone] = g
	}
	g.failures++
	if g.since.IsZero() {
		g.since = now
	}
	d := backoff(g.failures)
	var me *managerapi.Error
	if errors.As(err, &me) && time.Duration(me.RetryAfterSeconds)*time.Second > d {
		d = time.Duration(me.RetryAfterSeconds) * time.Second
	}
	if d > backoffCap {
		d = backoffCap
	}
	g.next = now.Add(d)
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
