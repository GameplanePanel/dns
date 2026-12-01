package hub

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
)

// managerHealth is the health state of one configured manager.
type managerHealth struct {
	failingSince time.Time
	unreachable  bool
	// instance is the process identifier the manager last reported.
	instance string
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

// CheckHealth asks every manager for its health once. After healthGrace of
// continuous failures the manager's zones are marked ManagerUnreachable. When a
// manager answers again its zones return to Connected, its hosted content is
// sent again, and the record sets that are not Published are requeued. The
// same recovery runs when a manager reports a new process instance, so a
// restart shorter than the grace period still gets its hosted content back.
func (h *Hub) CheckHealth(ctx context.Context) error {
	var errs []error
	for name, m := range h.managers {
		resp, err := m.Health(ctx)
		st := h.healthOf(name)
		now := h.now()
		if err == nil {
			wasDown := st.unreachable
			restarted := st.instance != "" && resp.Instance != "" && resp.Instance != st.instance
			if resp.Instance != "" {
				st.instance = resp.Instance
			}
			st.failingSince = time.Time{}
			st.unreachable = false
			if wasDown || restarted {
				if rerr := h.recoverManager(ctx, name); rerr != nil {
					errs = append(errs, rerr)
				}
			}
			continue
		}
		if st.failingSince.IsZero() {
			st.failingSince = now
		}
		if !st.unreachable && now.Sub(st.failingSince) >= healthGrace {
			st.unreachable = true
			if merr := h.markManagerZones(ctx, name, st.failingSince); merr != nil {
				errs = append(errs, merr)
			}
		}
	}
	return errors.Join(errs...)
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

// recoverManager restores the zones of a manager that answers again.
func (h *Hub) recoverManager(ctx context.Context, name string) error {
	zones, err := h.listZones(ctx)
	if err != nil {
		return err
	}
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
				return err
			}
		}
		if name == zoneManagerKey && z.Spec.Kind == crd.ZoneKindHosted {
			if err := h.resendHosted(ctx, z.Spec.Zone); err != nil {
				return err
			}
		}
	}
	return h.requeueUnsettled(ctx)
}

// resendHosted sends the last content again with the same serial, because the
// zone manager serves nothing after a restart until the hub sends the zone.
// Without a remembered content the zone is synced from scratch.
func (h *Hub) resendHosted(ctx context.Context, apex string) error {
	memo, known := h.getMemo(apex)
	if !known {
		_, err := h.syncHosted(ctx, apex, false)
		return err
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
	unlock := h.lockZone(apex)
	defer unlock()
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
