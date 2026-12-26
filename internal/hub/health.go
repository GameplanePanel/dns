package hub

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// managerHealth is the health state of one configured manager.
type managerHealth struct {
	// lastOK is when the manager last answered a health check (zero until
	// it first does).
	lastOK       time.Time
	failingSince time.Time
	unreachable  bool
	// marked is set once every zone of an unreachable manager shows it. It
	// stays unset when marking fails, so the next failing check retries it.
	marked bool
	// instance is the process identifier the manager last reported.
	instance string
	// recovering is set while a recovery (see recoverManager) is owed: it
	// stays set when the recovery fails, so the next answer retries it.
	recovering bool
}

func (h *Hub) healthOf(name string) *managerHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.health[name]
	if !ok {
		st = &managerHealth{}
		h.health[name] = st
	}
	return st
}

// CheckHealth asks every manager for its health once. A manager that has not
// answered for healthGrace has its zones marked ManagerUnreachable (see
// unreachableDue); marking that fails runs again on every later failing check
// until every zone is marked. When a
// manager answers again its zones return to Connected, its hosted content is
// sent again, and the record sets that are not Published are requeued. The
// same recovery runs when a manager reports a new process instance, so a
// restart shorter than the grace period still gets its hosted content back.
// A recovery that fails runs again on every later answer until it succeeds.
func (h *Hub) CheckHealth(ctx context.Context) error {
	var errs []error
	for name, r := range h.pollHealth(ctx) {
		resp, err := r.resp, r.err
		st := h.healthOf(name)
		now := h.now()
		if err == nil {
			wasDown := st.unreachable
			restarted := h.swapInstance(st, resp.Instance)
			st.lastOK = now
			st.failingSince = time.Time{}
			st.unreachable = false
			st.marked = false
			if wasDown || restarted {
				st.recovering = true
			}
			if st.recovering {
				if rerr := h.recoverManager(ctx, name); rerr != nil {
					errs = append(errs, rerr)
				} else {
					st.recovering = false
				}
			}
			continue
		}
		if st.failingSince.IsZero() {
			st.failingSince = now
		}
		if !st.unreachable && st.unreachableDue(now) {
			st.unreachable = true
		}
		if st.unreachable && !st.marked {
			if merr := h.markManagerZones(ctx, name, st.failingSince); merr != nil {
				errs = append(errs, merr)
			} else {
				st.marked = true
			}
		}
	}
	return errors.Join(errs...)
}

// swapInstance stores the process instance a manager reported and reports
// whether it replaces another one. An empty instance changes nothing.
func (h *Hub) swapInstance(st *managerHealth, instance string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if instance == "" {
		return false
	}
	restarted := st.instance != "" && instance != st.instance
	st.instance = instance
	return restarted
}

// learnInstance asks manager name for its process instance when the hub does
// not know it yet. It runs before hosted content is sent: the first health
// check comes healthInterval after the hub starts, so without it a zone
// manager that restarts between that first send and the check would look like
// the one that got the content, and stay empty. A failed call is left to the
// send that follows, which reports it.
func (h *Hub) learnInstance(ctx context.Context, name string, m managerapi.Manager) {
	st := h.healthOf(name)
	h.mu.Lock()
	known := st.instance != ""
	h.mu.Unlock()
	if known {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, healthCallTimeout)
	defer cancel()
	resp, err := m.Health(callCtx)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if st.instance == "" {
		st.instance = resp.Instance
	}
}

// healthResult is one manager's answer to a health check.
type healthResult struct {
	resp managerapi.HealthResponse
	err  error
}

// pollHealth asks every manager for its health at the same time, each with
// healthCallTimeout, so one manager that hangs cannot delay the checks of the
// others past healthGrace.
func (h *Hub) pollHealth(ctx context.Context) map[string]healthResult {
	names := slices.Sorted(maps.Keys(h.managers))
	results := make([]healthResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		m := h.managers[name]
		wg.Go(func() {
			callCtx, cancel := context.WithTimeout(ctx, healthCallTimeout)
			defer cancel()
			resp, err := m.Health(callCtx)
			results[i] = healthResult{resp: resp, err: err}
		})
	}
	wg.Wait()
	out := make(map[string]healthResult, len(names))
	for i, name := range names {
		out[name] = results[i]
	}
	return out
}

// unreachableDue reports whether a failing manager has been silent long enough
// to be marked unreachable. The outage began after the last answer, so the
// time is counted from lastOK: counting from the first failed check would add
// up to one healthInterval on top of healthGrace. The check only runs every
// healthInterval, so the threshold is half an interval short of healthGrace:
// the check that falls healthGrace after lastOK marks the manager even when it
// runs a little early, so a stopped manager is marked within healthGrace of
// stopping (spec 046 US5: "within 2 minutes"). Before the first answer the first failure is the
// only reference.
func (st *managerHealth) unreachableDue(now time.Time) bool {
	since := st.lastOK
	if since.IsZero() {
		since = st.failingSince
	}
	return now.Sub(since) >= healthGrace-healthInterval/2
}

// markManagerZones sets every zone served by manager name to ManagerUnreachable.
// A zone that fails does not stop the others; the failures are returned together.
func (h *Hub) markManagerZones(ctx context.Context, name string, since time.Time) error {
	zones, err := h.listZones(ctx)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("manager %s has not answered since %s", name, since.UTC().Format("2006-01-02T15:04:05Z"))
	var errs []error
	for i := range zones {
		z := &zones[i]
		if managerKey(z) != name || z.Spec.Paused {
			continue
		}
		if err := h.patchZoneStatus(ctx, z.Name, func(s *crd.DNSZoneStatus) {
			s.State = crd.ManagerUnreachable
			s.Message = msg
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// recoverManager restores the zones of a manager that answers again. A zone
// that fails does not stop the others: every zone is tried, the record sets
// are requeued, and the failures are returned together.
func (h *Hub) recoverManager(ctx context.Context, name string) error {
	zones, err := h.listZones(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range zones {
		z := &zones[i]
		if managerKey(z) != name {
			continue
		}
		if z.Status.State == crd.ManagerUnreachable {
			if err := h.patchZoneStatus(ctx, z.Name, func(s *crd.DNSZoneStatus) {
				s.State = crd.Connected
				s.Message = ""
			}); err != nil {
				errs = append(errs, err)
			}
		}
		if name == zoneManagerKey && z.Spec.Kind == crd.ZoneKindHosted {
			if err := h.resendHosted(ctx, z.Spec.Zone, z.Spec.Paused); err != nil {
				errs = append(errs, err)
			}
		}
	}
	errs = append(errs, h.requeueUnsettled(ctx))
	return errors.Join(errs...)
}

// resendHosted sends the last content again with the same serial, because the
// zone manager serves nothing after a restart until the hub sends the zone.
// Without a remembered content the zone is synced from scratch. It is synced
// too while the answer to a newer content is lost: the zone manager may hold
// that one, and then refuses the older serial of the remembered content. A sync
// sends nothing for a paused zone, so there the lost content itself is sent
// again: it has the highest serial the zone manager may hold.
func (h *Hub) resendHosted(ctx context.Context, apex string, paused bool) error {
	_, known := h.getMemo(apex)
	_, lost := h.getUnconfirmed(apex)
	if (lost && !paused) || (!lost && !known) {
		_, err := h.syncHosted(ctx, apex, false)
		return err
	}
	// The content is read again under the zone lock, so a sync that ran in
	// between is not undone by resending older content.
	unlock := h.lockZone(apex)
	defer unlock()
	content, _ := h.getMemo(apex)
	if unconfirmed, ok := h.getUnconfirmed(apex); ok {
		content = unconfirmed
	}
	zones, err := h.listZones(ctx)
	if err != nil {
		return err
	}
	z := findZone(zones, apex)
	if z == nil {
		return nil
	}
	m, err := h.managerFor(z)
	if err != nil {
		return err
	}
	if _, err := m.PutHosted(ctx, apex, content.last); err != nil {
		h.noteFailure(apex, err)
		return fmt.Errorf("resend hosted zone %s: %w", apex, err)
	}
	h.noteSuccess(apex)
	h.setMemo(apex, content)
	return nil
}

// requeueUnsettled requeues every record set with a record that is not Published or Present.
func (h *Hub) requeueUnsettled(ctx context.Context) error {
	sets, err := h.listSets(ctx)
	if err != nil {
		return err
	}
	for i := range sets {
		for _, r := range sets[i].Status.Records {
			if r.State != crd.RecordStatePublished && r.State != crd.RecordStatePresent {
				h.requeue(sets[i].Namespace, sets[i].Name)
				break
			}
		}
	}
	return nil
}
