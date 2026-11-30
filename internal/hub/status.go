package hub

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
)

// keyOf returns the object key of a record set.
func keyOf(rs *crd.DNSRecordSet) types.NamespacedName {
	return types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}
}

// patchSetRecords replaces the per-record status of one record set and its
// observed generation. A set that no longer exists is ignored.
func (h *Hub) patchSetRecords(ctx context.Context, key types.NamespacedName, recs []crd.RecordStatus) error {
	var rs crd.DNSRecordSet
	if err := h.c.Get(ctx, key, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get record set %s: %w", key, err)
	}
	orig := rs.DeepCopy()
	rs.Status.Records = recs
	rs.Status.ObservedGeneration = rs.Generation
	if err := h.c.Status().Patch(ctx, &rs, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patch status of record set %s: %w", key, err)
	}
	return nil
}

// setRecordState sets the state of one named record in a set's status and
// leaves the other entries as they are.
func (h *Hub) setRecordState(ctx context.Context, key types.NamespacedName, name, recordType, state, reason string) error {
	var rs crd.DNSRecordSet
	if err := h.c.Get(ctx, key, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get record set %s: %w", key, err)
	}
	recs := make([]crd.RecordStatus, 0, len(rs.Status.Records))
	for _, r := range rs.Status.Records {
		if r.Name == name && r.Type == recordType {
			r.State = crd.RecordStatePublished
			if state != "" {
				r.State = state
			}
			r.Reason = reason
			r.AppliedValues = nil
		}
		recs = append(recs, r)
	}
	return h.patchSetRecords(ctx, key, recs)
}

// patchZoneStatus applies mutate to a fresh copy of the zone's status and
// writes it back. A zone that no longer exists is ignored.
func (h *Hub) patchZoneStatus(ctx context.Context, name string, mutate func(*crd.DNSZoneStatus)) error {
	var z crd.DNSZone
	if err := h.c.Get(ctx, types.NamespacedName{Name: name}, &z); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get dns zone %s: %w", name, err)
	}
	orig := z.DeepCopy()
	mutate(&z.Status)
	if err := h.c.Status().Patch(ctx, &z, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patch status of dns zone %s: %w", name, err)
	}
	return nil
}
