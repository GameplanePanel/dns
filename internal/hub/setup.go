package hub

import (
	"context"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
)

// SetupWithManager registers the record set and zone controllers, the health
// loop and the loop that retries owed zone count refreshes with mgr. The hub
// never watches Secrets.
func (h *Hub) SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("dns-record-set").
		For(&crd.DNSRecordSet{}).
		WatchesRawSource(source.Channel(h.kick, &handler.TypedEnqueueRequestForObject[client.Object]{})).
		Watches(&crd.DNSZone{}, handler.EnqueueRequestsFromMapFunc(h.mapZoneToSets)).
		Complete(reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			return h.ReconcileRecordSet(ctx, req.NamespacedName)
		})); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("dns-zone").
		For(&crd.DNSZone{}).
		Complete(reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			return h.ReconcileZone(ctx, req.Name)
		})); err != nil {
		return err
	}
	if err := mgr.Add(everyHealthInterval("dns manager health check", h.CheckHealth)); err != nil {
		return err
	}
	// A loop of its own, so a slow count cannot delay the health checks.
	return mgr.Add(everyHealthInterval("refresh dns zone record counts", h.refreshChangedZones))
}

// everyHealthInterval returns a runnable that calls run every healthInterval
// until the manager stops, and logs its errors under what.
func everyHealthInterval(what string, run func(context.Context) error) manager.RunnableFunc {
	return func(ctx context.Context) error {
		t := time.NewTicker(healthInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				if err := run(ctx); err != nil {
					log.FromContext(ctx).Error(err, what)
				}
			}
		}
	}
}

// mapZoneToSets requeues every record set that publishes into the zone that
// changed, by its apex or by the zone recorded in its status.
func (h *Hub) mapZoneToSets(ctx context.Context, obj client.Object) []reconcile.Request {
	z, ok := obj.(*crd.DNSZone)
	if !ok {
		return nil
	}
	apex := dnsname.Canonical(z.Spec.Zone)
	sets, err := h.listSets(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "list record sets for zone event")
		return nil
	}
	var out []reconcile.Request
	for i := range sets {
		if touchesZone(&sets[i], apex) {
			out = append(out, reconcile.Request{NamespacedName: keyOf(&sets[i])})
		}
	}
	return out
}

func touchesZone(rs *crd.DNSRecordSet, apex string) bool {
	if dnsname.Canonical(rs.Spec.Zone) == apex {
		return true
	}
	for _, rec := range rs.Spec.Records {
		n := dnsname.Canonical(rec.Name)
		if n == apex || strings.HasSuffix(n, "."+apex) {
			return true
		}
	}
	for _, st := range rs.Status.Records {
		if dnsname.Canonical(st.Zone) == apex {
			return true
		}
	}
	return false
}
