package hub

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

const (
	recordA    = "A"
	recordAAAA = "AAAA"
	recordSRV  = "SRV"
)

// recordTTL is the TTL a record is published with. A game server's records
// take the default TTL of their zone, which the admin sets per zone (spec 046,
// Assumptions); an admin record keeps the TTL the admin gave it.
func recordTTL(rs *crd.DNSRecordSet, zone *crd.DNSZone, rec crd.RecordSpec) int {
	if rs.Spec.Owner.Kind == crd.OwnerKindGameServer && zone.Spec.DefaultTTL > 0 {
		return int(zone.Spec.DefaultTTL)
	}
	return int(rec.TTL)
}

// publishRecord publishes one A, AAAA or SRV record of rs into a provider zone
// (spec 046, Edge Cases and FR-007/FR-010/FR-014). The caller holds the zone
// lock. It never deletes or overwrites a record without a matching marker, and
// a failed read or write leaves the provider untouched and returns Pending.
func (h *Hub) publishRecord(ctx context.Context, rs *crd.DNSRecordSet, zone *crd.DNSZone, m managerapi.Manager, rec crd.RecordSpec) crd.RecordStatus {
	apex := zone.Spec.Zone
	st := crd.RecordStatus{Name: rec.Name, Type: rec.Type, Zone: apex, State: crd.RecordStatePending}
	ttl := recordTTL(rs, zone, rec)
	ref := refOf(rs)
	key := recordKeyOf(apex, ref, rec.Name, rec.Type)
	want := fmt.Sprintf("%d %q", ttl, rec.Values)
	if _, blocked := h.blocked(apex); blocked || h.recordBlocked(key, want) {
		return h.pendingWrite(st, key)
	}

	existing, err := m.Records(ctx, apex, rec.Name, rec.Type)
	if err != nil {
		h.noteFailure(apex, err)
		return pendingRead(st, err)
	}
	markers, err := h.readMarkers(ctx, apex, m, rec.Name)
	if err != nil {
		h.noteFailure(apex, err)
		return pendingRead(st, err)
	}
	// Only the read worked: a backoff window that a failed write opened stays
	// open, or every retry would start again at the shortest wait.
	h.noteReadSuccess(apex)

	live := flatten(existing.Records)
	cur := markerOf(markers, rec.Type)

	if rec.Type == recordSRV && cur != nil && h.isSelf(*cur, ref) {
		// Published before, for example while the hostname was free or by an
		// older hub: it goes when the hostname is not this set's to share.
		taken, err := h.hostTaken(ctx, apex, m, ref, rec)
		if err != nil {
			h.noteFailure(apex, err)
			return pendingRead(st, err)
		}
		if taken != "" {
			if err := h.deleteOwned(ctx, apex, m, ref, rec.Name, rec.Type); err != nil {
				return h.pendingWrite(st, key)
			}
			st.State = crd.RecordStateNotPublished
			st.Reason = taken
			return st
		}
	}

	switch {
	case cur != nil && !h.isSelf(*cur, ref):
		st.State = crd.RecordStateNotPublished
		st.Reason = "Not published: name owned by server " + h.ownerLabel(*cur)
		return st
	case cur == nil && h.otherAddressOwner(markers, ref, rec.Type) != nil:
		// The name's other address record belongs to another server: an
		// AAAA record is not added next to its A record, or the reverse.
		st.State = crd.RecordStateNotPublished
		st.Reason = "Not published: name owned by server " + h.ownerLabel(*h.otherAddressOwner(markers, ref, rec.Type))
		return st
	case cur == nil && len(existing.Records) > 0:
		// Unowned record: never written. Matching values count as present.
		if sameSet(live, rec.Values) {
			st.State = crd.RecordStatePresent
			st.Reason = "Present (not owned by Gameplane)"
			st.AppliedValues = slices.Clone(rec.Values)
			return st
		}
		st.State = crd.RecordStateNotPublished
		st.Reason = "Not published: record exists and is not owned by Gameplane"
		return st
	case cur != nil && len(existing.Records) == 1 && sameSet(live, rec.Values) && existing.Records[0].TTL == ttl:
		h.forgetRecord(key)
		st.State = crd.RecordStatePublished
		// The wanted spelling, not the provider's: the operator compares it
		// with the values it asked for.
		st.AppliedValues = slices.Clone(rec.Values)
		return st
	}

	if cur == nil && rec.Type == recordSRV {
		reason, err := h.addressReady(ctx, apex, m, rs, rec)
		if err != nil {
			h.noteFailure(apex, err)
			return pendingRead(st, err)
		}
		if reason != "" {
			st.State = crd.RecordStateNotPublished
			st.Reason = reason
			return st
		}
	}

	req := managerapi.PutRecordRequest{
		Record: managerapi.Record{Name: rec.Name, Type: rec.Type, TTL: ttl, Values: rec.Values},
		Marker: h.marker(ref, rec.Type),
	}
	resp, err := m.PutRecord(ctx, apex, req)
	if err != nil {
		h.noteWriteFailure(key, want, err)
		return h.pendingWrite(st, key)
	}
	h.noteWriteSuccess(key)
	h.markChanged(apex)
	st.State = crd.RecordStatePublished
	st.AppliedValues = resp.Applied.Values
	if len(st.AppliedValues) == 0 {
		st.AppliedValues = rec.Values
	}
	applied := metav1.NewTime(h.now())
	st.LastAppliedTime = &applied
	return st
}

// addressReady reports whether every host an SRV record points at has an
// address record this set may rely on. It returns a not-published reason, or
// "" when the SRV record may be published.
func (h *Hub) addressReady(ctx context.Context, apex string, m managerapi.Manager, rs *crd.DNSRecordSet, srv crd.RecordSpec) (string, error) {
	for _, v := range srv.Values {
		host, ok := srvTarget(v)
		if !ok {
			return "Not published: invalid SRV value " + v, nil
		}
		reason, err := h.hostReady(ctx, apex, m, rs, host)
		if err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// sharesNamespace reports whether the owner a marker names may share its
// hostname with ref: only servers of one namespace of this cluster may, because
// permissions are given per namespace. Without this rule a server could send
// the players of another tenant's hostname to its own port.
func (h *Hub) sharesNamespace(mk owner.Marker, ref ownerRef) bool {
	return mk.Cluster == h.cluster && mk.Namespace == ref.Namespace
}

// takenBy returns the not-published reason when an address record at a host
// with these markers belongs to an owner ref may not share the host with.
func (h *Hub) takenBy(markers []owner.Marker, ref ownerRef) string {
	for _, t := range []string{recordA, recordAAAA} {
		if mk := markerOf(markers, t); mk != nil && !h.sharesNamespace(*mk, ref) {
			return "Not published: name owned by server " + h.ownerLabel(*mk)
		}
	}
	return ""
}

// hostTaken runs takenBy for every target of an SRV record.
func (h *Hub) hostTaken(ctx context.Context, apex string, m managerapi.Manager, ref ownerRef, srv crd.RecordSpec) (string, error) {
	for _, v := range srv.Values {
		host, ok := srvTarget(v)
		if !ok {
			continue
		}
		markers, err := h.readMarkers(ctx, apex, m, host)
		if err != nil {
			return "", err
		}
		if reason := h.takenBy(markers, ref); reason != "" {
			return reason, nil
		}
	}
	return "", nil
}

// hostReady checks one SRV target. The set's own address records for the host
// must be owned by it, be owned by another server of its namespace with the
// same address (a shared hostname), or be unowned and equal to the desired
// address (Present).
func (h *Hub) hostReady(ctx context.Context, apex string, m managerapi.Manager, rs *crd.DNSRecordSet, host string) (string, error) {
	own := ownAddresses(rs, host)
	if len(own) == 0 {
		return "Not published: no address record for " + host, nil
	}
	markers, err := h.readMarkers(ctx, apex, m, host)
	if err != nil {
		return "", err
	}
	ref := refOf(rs)
	if reason := h.takenBy(markers, ref); reason != "" {
		return reason, nil
	}
	for _, t := range []string{recordA, recordAAAA} {
		vals, ok := own[t]
		if !ok {
			continue
		}
		ex, err := m.Records(ctx, apex, host, t)
		if err != nil {
			return "", fmt.Errorf("read %s %s: %w", t, host, err)
		}
		live := flatten(ex.Records)
		cur := markerOf(markers, t)
		switch {
		case cur != nil && h.isSelf(*cur, ref):
			continue
		case cur != nil:
			if sameSet(live, vals) {
				continue
			}
			return "Not published: " + host + " points to server " + h.ownerLabel(*cur) + "'s address", nil
		case len(ex.Records) == 0:
			return "Not published: no address record for " + host, nil
		case sameSet(live, vals):
			continue
		default:
			return "Not published: record exists and is not owned by Gameplane", nil
		}
	}
	return "", nil
}

// withdrawRecord removes one record ref published into apex. Address records
// are handed to another server with the same address when one exists (the
// record stays unchanged); otherwise the SRV records that depend on them are
// withdrawn first. The caller holds the zone lock.
func (h *Hub) withdrawRecord(ctx context.Context, apex string, m managerapi.Manager, sets []crd.DNSRecordSet, ref ownerRef, name, recordType string) error {
	key := recordKeyOf(apex, ref, name, recordType)
	if recordType == recordSRV {
		return h.deleteOwned(ctx, apex, m, ref, name, recordType)
	}
	ex, err := m.Records(ctx, apex, name, recordType)
	if err != nil {
		h.noteFailure(apex, err)
		return fmt.Errorf("read %s %s: %w", recordType, name, err)
	}
	markers, err := h.readMarkers(ctx, apex, m, name)
	if err != nil {
		h.noteFailure(apex, err)
		return fmt.Errorf("read markers of %s: %w", name, err)
	}
	cur := markerOf(markers, recordType)
	if cur == nil || !h.isSelf(*cur, ref) {
		// Not ours: leave it alone (FR-007).
		h.forgetRecord(key)
		return nil
	}

	values := flatten(ex.Records)
	if len(values) > 0 {
		if next := h.handoverOwner(sets, ref, name, recordType, values); next != nil {
			ttl := ex.Records[0].TTL
			_, err := m.PutRecord(ctx, apex, managerapi.PutRecordRequest{
				Record: managerapi.Record{Name: name, Type: recordType, TTL: ttl, Values: values},
				Marker: h.marker(refOf(next), recordType),
			})
			if err != nil {
				h.noteWriteFailure(key, withdrawal, err)
				return fmt.Errorf("hand %s %s to another server: %w", recordType, name, err)
			}
			h.noteWriteSuccess(key)
			h.requeue(next.Namespace, next.Name)
			return nil
		}
	}

	for _, dep := range srvDependents(sets, ref, name) {
		if err := h.deleteOwned(ctx, apex, m, dep.ref, dep.srvName, recordSRV); err != nil {
			return err
		}
		reason := "Not published: no address record for " + name
		if err := h.setRecordState(ctx, dep.key, dep.srvName, recordSRV, crd.RecordStateNotPublished, reason); err != nil {
			return err
		}
		h.requeue(dep.key.Namespace, dep.key.Name)
	}
	return h.deleteOwned(ctx, apex, m, ref, name, recordType)
}

// deleteOwned deletes one record when the marker at the provider names ref.
// A record that is not owned (not_owned) is already gone for this owner.
func (h *Hub) deleteOwned(ctx context.Context, apex string, m managerapi.Manager, ref ownerRef, name, recordType string) error {
	key := recordKeyOf(apex, ref, name, recordType)
	err := m.DeleteRecord(ctx, apex, managerapi.DeleteRecordRequest{
		Name:   name,
		Type:   recordType,
		Marker: h.marker(ref, recordType),
	})
	if err == nil {
		h.noteWriteSuccess(key)
		h.markChanged(apex)
		return nil
	}
	if managerCode(err) == managerapi.CodeNotOwned {
		h.forgetRecord(key)
		return nil
	}
	h.noteWriteFailure(key, withdrawal, err)
	return fmt.Errorf("delete %s %s: %w", recordType, name, err)
}

// readMarkers returns the parsed ownership markers at name. A marker that does
// not parse is an error: the hub does not guess who owns a record.
func (h *Hub) readMarkers(ctx context.Context, apex string, m managerapi.Manager, name string) ([]owner.Marker, error) {
	resp, err := m.Records(ctx, apex, owner.MarkerName(name), "TXT")
	if err != nil {
		return nil, err
	}
	var out []owner.Marker
	for _, rec := range resp.Records {
		for _, v := range rec.Values {
			mk, err := owner.Parse(v)
			if err != nil {
				return nil, fmt.Errorf("marker at %s: %w", owner.MarkerName(name), err)
			}
			out = append(out, mk)
		}
	}
	return out, nil
}

// otherAddressOwner returns the marker of the other address record type at
// the same name (AAAA for A, A for AAAA) when another owner than ref holds it.
func (h *Hub) otherAddressOwner(mks []owner.Marker, ref ownerRef, recordType string) *owner.Marker {
	other := recordAAAA
	switch recordType {
	case recordA:
	case recordAAAA:
		other = recordA
	default:
		return nil
	}
	if m := markerOf(mks, other); m != nil && !h.isSelf(*m, ref) {
		return m
	}
	return nil
}

// markerOf returns the marker for one record type, or nil.
func markerOf(mks []owner.Marker, recordType string) *owner.Marker {
	for i := range mks {
		if mks[i].Type == recordType {
			return &mks[i]
		}
	}
	return nil
}

// srvDependent is an SRV record of another record set that points at a host.
type srvDependent struct {
	key     types.NamespacedName
	ref     ownerRef
	srvName string
}

// srvDependents lists the SRV records of the other live sets whose target is host.
func srvDependents(sets []crd.DNSRecordSet, self ownerRef, host string) []srvDependent {
	var out []srvDependent
	for i := range sets {
		rs := &sets[i]
		ref := refOf(rs)
		if ref == self || !rs.DeletionTimestamp.IsZero() {
			continue
		}
		for _, rec := range rs.Spec.Records {
			if rec.Type == recordSRV && pointsAt(rec, host) {
				out = append(out, srvDependent{key: keyOf(rs), ref: ref, srvName: rec.Name})
			}
		}
	}
	return out
}

// pointsAt reports whether one SRV record has host as a target.
func pointsAt(rec crd.RecordSpec, host string) bool {
	for _, v := range rec.Values {
		if t, ok := srvTarget(v); ok && t == dnsname.Canonical(host) {
			return true
		}
	}
	return false
}

// handoverOwner returns the other live set that takes over an address record
// being withdrawn: one with an SRV record at the host and its own address
// record equal to values. It returns nil when no such set exists.
func (h *Hub) handoverOwner(sets []crd.DNSRecordSet, self ownerRef, host, recordType string, values []string) *crd.DNSRecordSet {
	for i := range sets {
		rs := &sets[i]
		if refOf(rs) == self || !rs.DeletionTimestamp.IsZero() {
			continue
		}
		own, ok := ownAddresses(rs, host)[recordType]
		if !ok || !sameSet(own, values) {
			continue
		}
		for _, rec := range rs.Spec.Records {
			if rec.Type == recordSRV && pointsAt(rec, host) {
				return rs
			}
		}
	}
	return nil
}

// ownAddresses returns the set's own A and AAAA values for host, by type.
func ownAddresses(rs *crd.DNSRecordSet, host string) map[string][]string {
	out := map[string][]string{}
	want := dnsname.Canonical(host)
	for _, rec := range rs.Spec.Records {
		if dnsname.Canonical(rec.Name) != want || (rec.Type != recordA && rec.Type != recordAAAA) {
			continue
		}
		out[rec.Type] = append(out[rec.Type], rec.Values...)
	}
	return out
}

// srvTarget returns the normalized target host of an SRV value
// ("priority weight port target.").
func srvTarget(value string) (string, bool) {
	f := strings.Fields(value)
	if len(f) != 4 {
		return "", false
	}
	t := dnsname.Canonical(f[3])
	return t, t != ""
}

// flatten returns every value of recs.
func flatten(recs []managerapi.Record) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.Values...)
	}
	return out
}

// pendingWrite marks a record Pending because the provider is not accepting
// changes, with the time the failures started.
func (h *Hub) pendingWrite(st crd.RecordStatus, key recordKey) crd.RecordStatus {
	st.State = crd.RecordStatePending
	since := h.recordPendingSince(key)
	if since.IsZero() {
		since = h.now()
	}
	st.Reason = "Pending: provider not accepting changes since " + since.UTC().Format(time.RFC3339)
	return st
}

func pendingRead(st crd.RecordStatus, err error) crd.RecordStatus {
	st.State = crd.RecordStatePending
	st.Reason = "Pending: could not read existing records: " + err.Error()
	return st
}
