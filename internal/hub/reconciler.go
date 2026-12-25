package hub

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
)

const hostedPendingReason = "Pending: zone content is being published"

// recKey identifies one record of a set by name and type.
func recKey(name, recordType string) string {
	return dnsname.Canonical(name) + "|" + recordType
}

// ReconcileRecordSet brings one DNSRecordSet into the provider zones and the
// hosted zones, withdraws records it no longer declares, and writes its status.
func (h *Hub) ReconcileRecordSet(ctx context.Context, key types.NamespacedName) (ctrl.Result, error) {
	var rs crd.DNSRecordSet
	if err := h.c.Get(ctx, key, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get record set %s: %w", key, err)
	}
	zones, err := h.listZones(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	sets, err := h.listSets(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !rs.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, h.finalizeSet(ctx, &rs, zones, sets)
	}
	if !controllerutil.ContainsFinalizer(&rs, crd.WithdrawFinalizer) {
		orig := rs.DeepCopy()
		controllerutil.AddFinalizer(&rs, crd.WithdrawFinalizer)
		if err := h.c.Patch(ctx, &rs, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to record set %s: %w", key, err)
		}
	}

	ref := refOf(&rs)
	var out []crd.RecordStatus
	wanted := map[string]bool{}
	hostedZones := map[string]bool{}
	for _, rec := range rs.Spec.Records {
		wanted[recKey(rec.Name, rec.Type)] = true
		out = append(out, h.publishSpecRecord(ctx, &rs, zones, rec, hostedZones))
	}

	// Records that left the spec are withdrawn from their provider zone.
	for _, old := range rs.Status.Records {
		z := findZone(zones, old.Zone)
		if z != nil && z.Spec.Kind == crd.ZoneKindHosted {
			// Hosted content is rebuilt without the record below. The zone is
			// named here too, because no record left in the spec may route to
			// it any more: the last one was removed or now has another zone.
			hostedZones[z.Spec.Zone] = true
			continue
		}
		if z == nil || wanted[recKey(old.Name, old.Type)] {
			continue
		}
		st, err := h.withdrawStatus(ctx, sets, ref, z, old)
		if err != nil {
			return ctrl.Result{}, err
		}
		if st != nil {
			out = append(out, *st)
		}
	}

	hostedByKey := map[types.NamespacedName][]crd.RecordStatus{}
	for apex := range hostedZones {
		res, err := h.syncHosted(ctx, apex, false)
		if err != nil {
			return ctrl.Result{}, err
		}
		for k, v := range res {
			// A set can have records in several hosted zones.
			hostedByKey[k] = append(hostedByKey[k], v...)
		}
	}
	out = mergeHosted(out, hostedByKey[key], hostedZones)

	if err := h.patchSetRecords(ctx, key, out); err != nil {
		return ctrl.Result{}, err
	}
	if err := h.refreshChangedZones(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: h.requeueFor(ref, out)}, nil
}

// publishSpecRecord returns the status of one declared record. Hosted records
// get a placeholder that syncHosted replaces; their zone is recorded in hostedZones.
func (h *Hub) publishSpecRecord(ctx context.Context, rs *crd.DNSRecordSet, zones []crd.DNSZone, rec crd.RecordSpec, hostedZones map[string]bool) crd.RecordStatus {
	st := crd.RecordStatus{Name: rec.Name, Type: rec.Type, State: crd.RecordStateNotPublished}
	z := zoneFor(rs, rec.Name, zones)
	if z == nil {
		st.Reason = "Not published: no connected zone for " + rec.Name
		return st
	}
	st.Zone = z.Spec.Zone
	if z.Spec.Kind == crd.ZoneKindHosted {
		hostedZones[z.Spec.Zone] = true
		st.State = crd.RecordStatePending
		st.Reason = hostedPendingReason
		return st
	}
	if rs.Spec.Owner.Kind == crd.OwnerKindAdmin {
		st.Reason = "Not published: Admin record sets are only valid for Hosted zones"
		return st
	}
	rec, reason := checkedRecord(rec)
	if reason != "" {
		st.Reason = reason
		return st
	}
	if z.Spec.Paused {
		// A paused zone gets no change at all: no read, no write.
		st.State = crd.RecordStatePending
		st.Reason = "Pending: zone is paused"
		return st
	}
	m, err := h.managerFor(z)
	if err != nil {
		st.State = crd.RecordStatePending
		st.Reason = "Pending: " + err.Error()
		return st
	}
	unlock := h.lockZone(z.Spec.Zone)
	defer unlock()
	return h.publishRecord(ctx, rs, z, m, rec)
}

// withdrawStatus withdraws a record that left the spec. It returns nil when the
// entry can be dropped, or a Pending entry that keeps the record listed for retry.
func (h *Hub) withdrawStatus(ctx context.Context, sets []crd.DNSRecordSet, ref ownerRef, z *crd.DNSZone, old crd.RecordStatus) (*crd.RecordStatus, error) {
	if z.Spec.Paused {
		return &crd.RecordStatus{Name: old.Name, Type: old.Type, Zone: old.Zone, State: crd.RecordStatePending, Reason: "Pending: zone is paused"}, nil
	}
	m, err := h.managerFor(z)
	if err != nil {
		return nil, err
	}
	unlock := h.lockZone(z.Spec.Zone)
	werr := h.withdrawRecord(ctx, z.Spec.Zone, m, sets, ref, old.Name, old.Type)
	unlock()
	// A failed withdrawal is not an error of the reconcile: the record stays
	// listed as Pending so the next pass retries it.
	return withdrawOutcome(old, werr), nil
}

// withdrawOutcome returns nil when the withdrawal worked, or the Pending entry
// that keeps the record listed when it failed.
func withdrawOutcome(old crd.RecordStatus, werr error) *crd.RecordStatus {
	if werr == nil {
		return nil
	}
	return &crd.RecordStatus{
		Name: old.Name, Type: old.Type, Zone: old.Zone,
		State:  crd.RecordStatePending,
		Reason: "Pending: withdrawal failed: " + werr.Error(),
	}
}

// mergeHosted replaces the placeholders of this set's hosted records with the
// outcome of the hosted sync. Records in zones this set does not use are kept.
func mergeHosted(out, hosted []crd.RecordStatus, hostedZones map[string]bool) []crd.RecordStatus {
	if len(hostedZones) == 0 {
		return out
	}
	byKey := map[string]crd.RecordStatus{}
	for _, s := range hosted {
		byKey[recKey(s.Name, s.Type)] = s
	}
	res := make([]crd.RecordStatus, 0, len(out))
	for _, s := range out {
		if hostedZones[s.Zone] {
			if hs, ok := byKey[recKey(s.Name, s.Type)]; ok {
				res = append(res, hs)
				continue
			}
		}
		res = append(res, s)
	}
	return res
}

// requeueFor chooses the next reconcile of a set from its record states:
// Pending records retry on the backoff, NotPublished records are rechecked
// periodically so that a hand-over or a freed name is picked up.
func (h *Hub) requeueFor(ref ownerRef, recs []crd.RecordStatus) time.Duration {
	var d time.Duration
	for _, r := range recs {
		switch r.State {
		case crd.RecordStatePending:
			d = max(d, backoffBase, h.recordWait(recordKeyOf(r.Zone, ref, r.Name, r.Type)))
		case crd.RecordStateNotPublished:
			if notPublishedRequeue > d {
				d = notPublishedRequeue
			}
		}
	}
	return d
}

// finalizeSet withdraws every record the deleted set owns, then removes the
// finalizer. A failed withdrawal keeps the finalizer so the next reconcile retries.
func (h *Hub) finalizeSet(ctx context.Context, rs *crd.DNSRecordSet, zones []crd.DNSZone, sets []crd.DNSRecordSet) error {
	if !controllerutil.ContainsFinalizer(rs, crd.WithdrawFinalizer) {
		return nil
	}
	ref := refOf(rs)
	type target struct {
		name, typ string
		zone      *crd.DNSZone
	}
	targets := map[string]target{}
	for _, rec := range rs.Spec.Records {
		targets[recKey(rec.Name, rec.Type)] = target{name: rec.Name, typ: rec.Type, zone: zoneFor(rs, rec.Name, zones)}
	}
	for _, st := range rs.Status.Records {
		k := recKey(st.Name, st.Type)
		if _, ok := targets[k]; !ok {
			targets[k] = target{name: st.Name, typ: st.Type, zone: findZone(zones, st.Zone)}
		}
	}

	hostedApex := map[string]bool{}
	for _, t := range targets {
		if t.zone == nil {
			continue
		}
		if t.zone.Spec.Paused {
			// Paused zones are not changed; their records stay in place.
			continue
		}
		if t.zone.Spec.Kind == crd.ZoneKindHosted {
			hostedApex[t.zone.Spec.Zone] = true
			continue
		}
		m, err := h.managerFor(t.zone)
		if err != nil {
			return err
		}
		unlock := h.lockZone(t.zone.Spec.Zone)
		err = h.withdrawRecord(ctx, t.zone.Spec.Zone, m, sets, ref, t.name, t.typ)
		unlock()
		if err != nil {
			return fmt.Errorf("withdraw %s %s: %w", t.typ, t.name, err)
		}
	}
	for apex := range hostedApex {
		if _, err := h.syncHosted(ctx, apex, false); err != nil {
			return err
		}
	}

	orig := rs.DeepCopy()
	controllerutil.RemoveFinalizer(rs, crd.WithdrawFinalizer)
	if err := h.c.Patch(ctx, rs, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("remove finalizer from record set %s/%s: %w", rs.Namespace, rs.Name, err)
	}
	h.forgetRecords(func(k recordKey) bool { return k.ref == ref })
	return h.refreshChangedZones(ctx)
}
