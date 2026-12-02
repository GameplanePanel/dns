package hub

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// testAnnotation, when changed on a DNSZone, makes the hub run the write test
// again (contracts/crds.md).
const testAnnotation = "gameplane.local/dns-test"

// zoneRecheckAfter is how soon a zone whose check failed is tried again.
var zoneRecheckAfter = ctrl.Result{RequeueAfter: notPublishedRequeue}

// checkKey identifies the spec and test request a zone was last checked for.
type checkKey struct {
	generation int64
	annotation string
}

// ReconcileZone runs the write test when the zone is new or its test
// annotation changed, maps the outcome to status.state, syncs hosted content,
// and manages the zone finalizer.
func (h *Hub) ReconcileZone(ctx context.Context, name string) (ctrl.Result, error) {
	var z crd.DNSZone
	if err := h.c.Get(ctx, types.NamespacedName{Name: name}, &z); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get dns zone %s: %w", name, err)
	}
	if !z.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, h.finalizeZone(ctx, &z)
	}
	if !controllerutil.ContainsFinalizer(&z, ZoneFinalizer) {
		orig := z.DeepCopy()
		controllerutil.AddFinalizer(&z, ZoneFinalizer)
		if err := h.c.Patch(ctx, &z, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to dns zone %s: %w", name, err)
		}
	}
	if z.Spec.Paused {
		return ctrl.Result{}, h.patchZoneStatus(ctx, name, func(s *crd.DNSZoneStatus) {
			s.Message = "Paused: no changes are made to this zone"
		})
	}

	m, err := h.managerFor(&z)
	if err != nil {
		return ctrl.Result{}, h.patchZoneStatus(ctx, name, func(s *crd.DNSZoneStatus) {
			s.State = crd.Pending
			s.Message = err.Error()
		})
	}

	want := checkKey{generation: z.Generation, annotation: z.Annotations[testAnnotation]}
	h.mu.Lock()
	prev, seen := h.checked[name]
	h.mu.Unlock()
	if !seen || prev != want {
		res, err := h.checkZone(ctx, &z, m)
		if err != nil || res.RequeueAfter > 0 {
			return res, err
		}
	}

	if z.Spec.Kind == crd.ZoneKindHosted {
		if _, err := h.syncHosted(ctx, z.Spec.Zone, false); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// checkZone runs CheckZone and records the outcome. A failed check is retried
// later and is not remembered as a completed check.
func (h *Hub) checkZone(ctx context.Context, z *crd.DNSZone, m managerapi.Manager) (ctrl.Result, error) {
	name := z.Name
	_, cerr := m.CheckZone(ctx, z.Spec.Zone)
	state, msg := zoneStateFor(cerr)

	var owned int32
	if cerr == nil && z.Spec.Kind == crd.ZoneKindProvider {
		if resp, err := m.Owned(ctx, z.Spec.Zone, h.cluster); err == nil {
			owned = countInt32(len(resp.Records))
		}
	}
	// Only a passed check is remembered: a failed one runs again on the
	// requeue below, so a zone recovers once its credentials are fixed.
	if cerr == nil {
		h.mu.Lock()
		h.checked[name] = checkKey{generation: z.Generation, annotation: z.Annotations[testAnnotation]}
		h.mu.Unlock()
	}
	if cerr == nil {
		h.noteSuccess(z.Spec.Zone)
	} else {
		h.noteFailure(z.Spec.Zone, cerr)
	}

	now := metav1.NewTime(h.now())
	if err := h.patchZoneStatus(ctx, name, func(s *crd.DNSZoneStatus) {
		s.State = state
		s.Message = msg
		if cerr == nil {
			s.LastSyncTime = &now
			s.OwnedRecords = owned
		}
	}); err != nil {
		return ctrl.Result{}, err
	}
	// A zone that is not connected is checked again later; the failure itself
	// is already recorded in the zone status above.
	if state != crd.Connected {
		return zoneRecheckAfter, nil
	}
	return ctrl.Result{}, nil
}

// zoneStateFor maps a CheckZone outcome to DNSZone.status.state and a message.
func zoneStateFor(err error) (string, string) {
	if err == nil {
		return crd.Connected, ""
	}
	if isUnreachable(err) {
		return crd.ManagerUnreachable, "manager unreachable: " + err.Error()
	}
	switch managerCode(err) {
	case managerapi.CodeCredentialsRejected:
		return crd.CredentialsRejected, err.Error()
	case managerapi.CodeZoneNotFound:
		return crd.ZoneNotFound, err.Error()
	case managerapi.CodeNoWritePermission:
		return crd.NoWritePermission, err.Error()
	default:
		return crd.Pending, err.Error()
	}
}

// finalizeZone withdraws every record the zone owns, unless the zone is paused
// (records stay in place), deletes the zone's Gameplane-created credentials
// Secret through its manager (see crd.DeleteCredentialsAnnotation), then removes the finalizer. A
// failure keeps the finalizer so that deletion is retried.
func (h *Hub) finalizeZone(ctx context.Context, z *crd.DNSZone) error {
	if !controllerutil.ContainsFinalizer(z, ZoneFinalizer) {
		return nil
	}
	if !z.Spec.Paused {
		if z.Spec.Kind == crd.ZoneKindHosted {
			if _, err := h.syncHosted(ctx, z.Spec.Zone, true); err != nil {
				return err
			}
		} else if err := h.withdrawZone(ctx, z); err != nil {
			return err
		}
	}
	if err := h.deleteZoneCredentials(ctx, z); err != nil {
		return err
	}
	orig := z.DeepCopy()
	controllerutil.RemoveFinalizer(z, ZoneFinalizer)
	if err := h.c.Patch(ctx, z, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("remove finalizer from dns zone %s: %w", z.Name, err)
	}
	return nil
}

// deleteZoneCredentials asks the provider manager of a removed zone to delete
// the zone's credentials Secret when the zone carries
// crd.DeleteCredentialsAnnotation. The hub itself never touches Secrets
// (FR-012). It runs after the withdrawal, because the manager needs the Secret
// to withdraw. A manager that does not support the call (an older version)
// leaves the Secret in place; any other failure keeps the finalizer so the
// removal is retried.
func (h *Hub) deleteZoneCredentials(ctx context.Context, z *crd.DNSZone) error {
	if z.Spec.Kind != crd.ZoneKindProvider || z.Spec.CredentialsSecretRef == "" {
		return nil
	}
	if z.Annotations[crd.DeleteCredentialsAnnotation] != "true" {
		return nil
	}
	m, err := h.managerFor(z)
	if err != nil {
		return err
	}
	d, ok := m.(managerapi.CredentialsDeleter)
	if !ok {
		return nil
	}
	if err := d.DeleteCredentials(ctx, z.Spec.Zone); err != nil {
		if managerCode(err) == managerapi.CodeNotSupported {
			return nil
		}
		return fmt.Errorf("delete credentials of dns zone %s: %w", z.Name, err)
	}
	return nil
}

// withdrawZone deletes every record the cluster owns in a provider zone. Owned
// returns markers index-aligned with its records; the delete uses each marker
// so the manager's ownership check still applies.
func (h *Hub) withdrawZone(ctx context.Context, z *crd.DNSZone) error {
	apex := z.Spec.Zone
	m, err := h.managerFor(z)
	if err != nil {
		return err
	}
	unlock := h.lockZone(apex)
	defer unlock()

	owned, err := m.Owned(ctx, apex, h.cluster)
	if err != nil {
		h.noteFailure(apex, err)
		return fmt.Errorf("list owned records of %s: %w", apex, err)
	}
	if len(owned.Markers) != len(owned.Records) {
		return fmt.Errorf("list owned records of %s: %d markers for %d records", apex, len(owned.Markers), len(owned.Records))
	}
	for i, rec := range owned.Records {
		err := m.DeleteRecord(ctx, apex, managerapi.DeleteRecordRequest{
			Name:   rec.Name,
			Type:   rec.Type,
			Marker: owned.Markers[i],
		})
		if err != nil && managerCode(err) != managerapi.CodeNotOwned {
			h.noteFailure(apex, err)
			return fmt.Errorf("withdraw %s %s from %s: %w", rec.Type, rec.Name, apex, err)
		}
	}
	h.noteSuccess(apex)
	return nil
}
