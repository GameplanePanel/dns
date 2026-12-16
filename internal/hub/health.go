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
// unreachableDue). When a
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
			restarted := st.instance != "" && resp.Instance != "" && resp.Instance != st.instance
			if resp.Instance != "" {
				st.instance = resp.Instance
			}
			st.lastOK = now
			st.failingSince = time.Time{}
			st.unreachable = false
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
			if merr := h.markManagerZones(ctx, name, st.failingSince); merr != nil {
				errs = append(errs, merr)
			}
		}
	}
	return errors.Join(errs...)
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
func (h *Hub) markManagerZones(ctx context.Context, name string, since time.Time) error {
	zones, err := h.listZones(ctx)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("manager %s has not answered since %s", name, since.UTC().Format("2006-01-02T15:04:05Z"))
	for i := range zones {
		z := &zones[i]
		if managerKey(z) != name || z.Spec.Paused {
			continue
		}
		if err := h.patchZoneStatus(ctx, z.Name, func(s *crd.DNSZoneStatus) {
			s.State = crd.ManagerUnreachable
			s.Message = msg
		}); err != nil {
			return err
		}
	}
	return nil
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
			if err := h.resendHosted(ctx, z.Spec.Zone); err != nil {
				errs = append(errs, err)
			}
		}
	}
	errs = append(errs, h.requeueUnsettled(ctx))
	return errors.Join(errs...)
}

// resendHosted sends the last content again with the same serial, because the
// zone manager serves nothing after a restart until the hub sends the zone.
// Without a remembered content the zone is synced from scratch.
func (h *Hub) resendHosted(ctx context.Context, apex string) error {
	if _, known := h.getMemo(apex); !known {
		_, err := h.syncHosted(ctx, apex, false)
		return err
	}
	// The memo is read again under the zone lock, so a sync that ran in
	// between is not undone by resending older content.
	unlock := h.lockZone(apex)
	defer unlock()
	memo, _ := h.getMemo(apex)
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
	if _, err := m.PutHosted(ctx, apex, memo.last); err != nil {
		h.noteFailure(apex, err)
		return fmt.Errorf("resend hosted zone %s: %w", apex, err)
	}
	h.noteSuccess(apex)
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
