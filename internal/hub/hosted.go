package hub

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// getMemo returns the remembered content of a hosted zone.
func (h *Hub) getMemo(apex string) (hostedMemo, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.hosted[apex]
	return m, ok
}

// setMemo remembers the content just sent to a hosted zone.
func (h *Hub) setMemo(apex string, m hostedMemo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hosted[apex] = m
}

// hostedMemo is the last zone content the hub sent to the zone manager. The
// hub keeps it in memory: after a restart the first sync sends content with a
// new serial and resets the journal, so IXFR falls back to AXFR.
type hostedMemo struct {
	last managerapi.HostedZone
}

// buildHosted returns the records a hosted zone serves and the per-record
// status of every record set routed to it (spec 046, FR-015, FR-019a).
// Admin record sets win over GameServer record sets of the same name and type;
// among GameServer sets the first by namespace and name wins.
func buildHosted(z *crd.DNSZone, zones []crd.DNSZone, sets []crd.DNSRecordSet, adminNamespace string) ([]managerapi.Record, map[types.NamespacedName][]crd.RecordStatus) {
	ordered := make([]crd.DNSRecordSet, 0, len(sets))
	ordered = append(ordered, sets...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ai := ordered[i].Spec.Owner.Kind == crd.OwnerKindAdmin
		aj := ordered[j].Spec.Owner.Kind == crd.OwnerKindAdmin
		if ai != aj {
			return ai
		}
		if ordered[i].Namespace != ordered[j].Namespace {
			return ordered[i].Namespace < ordered[j].Namespace
		}
		return ordered[i].Name < ordered[j].Name
	})

	type winner struct {
		admin  bool
		reason string
	}
	won := map[string]winner{}
	var recs []managerapi.Record
	statuses := map[types.NamespacedName][]crd.RecordStatus{}

	for i := range ordered {
		rs := &ordered[i]
		if !rs.DeletionTimestamp.IsZero() {
			continue
		}
		// Admin record sets count only in the release namespace; one made
		// elsewhere is refused with a reason instead of staying Pending.
		misplaced := rs.Spec.Owner.Kind == crd.OwnerKindAdmin && rs.Namespace != adminNamespace
		key := keyOf(rs)
		for _, rec := range rs.Spec.Records {
			zz := zoneFor(rs, rec.Name, zones)
			if zz == nil || normalizeName(zz.Spec.Zone) != normalizeName(z.Spec.Zone) {
				continue
			}
			st := crd.RecordStatus{Name: rec.Name, Type: rec.Type, Zone: z.Spec.Zone}
			k := recKey(rec.Name, rec.Type)
			if misplaced {
				st.State = crd.RecordStateNotPublished
				st.Reason = "Not published: Admin record sets must be in the release namespace"
			} else if prev, taken := won[k]; taken {
				st.State = crd.RecordStateNotPublished
				st.Reason = prev.reason
			} else {
				reason := "Not published: name owned by server " + rs.Spec.Owner.Name
				if rs.Spec.Owner.Kind == crd.OwnerKindAdmin {
					reason = "Not published: name is set by an admin record"
				}
				won[k] = winner{admin: rs.Spec.Owner.Kind == crd.OwnerKindAdmin, reason: reason}
				recs = append(recs, managerapi.Record{
					Name:   normalizeName(rec.Name),
					Type:   rec.Type,
					TTL:    recordTTL(rs, z, rec),
					Values: append([]string(nil), rec.Values...),
				})
				st.State = crd.RecordStatePublished
				st.AppliedValues = append([]string(nil), rec.Values...)
			}
			statuses[key] = append(statuses[key], st)
		}
	}
	sort.SliceStable(recs, func(i, j int) bool {
		if recs[i].Name != recs[j].Name {
			return recs[i].Name < recs[j].Name
		}
		return recs[i].Type < recs[j].Type
	})
	return recs, statuses
}

// nextSerial returns the zone serial for a new content: YYYYMMDDnn for today,
// and always strictly greater than prev, even when the date did not change or
// the clock went back.
func (h *Hub) nextSerial(prev int64) int64 {
	t := h.now().UTC()
	base := int64(t.Year())*1000000 + int64(t.Month())*10000 + int64(t.Day())*100 + 1
	if base > prev {
		return base
	}
	return prev + 1
}

// syncHosted sends the full content of hosted zone apex to its zone manager
// when it changed, bumping the serial and extending the journal. It writes the
// zone status and the status of every record set routed to the zone, and
// returns those record statuses. With drop, the zone is emptied (zone deletion).
func (h *Hub) syncHosted(ctx context.Context, apex string, drop bool) (map[types.NamespacedName][]crd.RecordStatus, error) {
	zones, err := h.listZones(ctx)
	if err != nil {
		return nil, err
	}
	z := findZone(zones, apex)
	if z == nil || z.Spec.Kind != crd.ZoneKindHosted || z.Spec.Hosted == nil {
		return nil, nil
	}
	sets, err := h.listSets(ctx)
	if err != nil {
		return nil, err
	}
	recs, statuses := buildHosted(z, zones, sets, h.namespace)

	unlock := h.lockZone(apex)
	defer unlock()

	if drop {
		recs = nil
		setStatuses(statuses, crd.RecordStateNotPublished, "Not published: zone is being removed")
	}
	if z.Spec.Paused && !drop {
		setStatuses(statuses, crd.RecordStatePending, "Pending: zone is paused")
		if err := h.writeHostedStatuses(ctx, apex, statuses); err != nil {
			return nil, err
		}
		return statuses, nil
	}

	m, err := h.managerFor(z)
	if err != nil {
		return nil, err
	}
	content := managerapi.HostedZone{
		SOA:     soaOf(z.Spec.Hosted.SOA),
		NS:      append([]string(nil), z.Spec.Hosted.Nameservers...),
		Records: recs,
	}
	memo, known := h.getMemo(apex)
	if known && z.Status.Serial != 0 && contentEqual(memo.last, content) {
		if err := h.writeHostedStatuses(ctx, apex, statuses); err != nil {
			return nil, err
		}
		return statuses, nil
	}

	serial := h.nextSerial(z.Status.Serial)
	if serial < 0 || serial > math.MaxUint32 {
		return nil, fmt.Errorf("hosted zone %s: serial %d is outside the wire range", apex, serial)
	}
	content.Serial = wireUint32(serial)

	// IXFR needs the previous content. Without it, or when the SOA or NS data
	// changed, the journal restarts and transfers fall back to AXFR.
	var journal []crd.JournalEntry
	if known && memo.last.SOA == content.SOA && sameStrings(memo.last.NS, content.NS) {
		journal = append(journal, z.Status.Journal...)
		journal = append(journal, journalEntry(serial, memo.last.Records, recs))
		if n := len(journal); n > maxJournal {
			journal = journal[n-maxJournal:]
		}
	}

	content.Journal = wireJournal(journal)
	resp, err := m.PutHosted(ctx, apex, content)
	if err != nil {
		h.noteFailure(apex, err)
		since := h.pendingSince(apex)
		setStatuses(statuses, crd.RecordStatePending, "Pending: zone manager not accepting content since "+since.UTC().Format(time.RFC3339))
		if werr := h.writeHostedStatuses(ctx, apex, statuses); werr != nil {
			return statuses, werr
		}
		return statuses, fmt.Errorf("put hosted zone %s: %w", apex, err)
	}
	if resp.Serial != content.Serial {
		return nil, fmt.Errorf("hosted zone %s: manager stored serial %d, want %d", apex, resp.Serial, content.Serial)
	}
	h.noteSuccess(apex)

	now := metav1.NewTime(h.now())
	owned := countInt32(len(recs))
	if err := h.patchZoneStatus(ctx, z.Name, func(s *crd.DNSZoneStatus) {
		s.Serial = serial
		s.Journal = journal
		s.OwnedRecords = owned
		s.LastSyncTime = &now
		s.State = crd.Connected
		s.Message = ""
	}); err != nil {
		return statuses, err
	}
	// Remember the content only once its serial and journal are saved. If the
	// status write fails, the next sync sends the same content with the same
	// serial again, which the zone manager accepts as no change.
	h.setMemo(apex, hostedMemo{last: content})
	for k := range statuses {
		for i := range statuses[k] {
			if statuses[k][i].State == crd.RecordStatePublished {
				t := now
				statuses[k][i].LastAppliedTime = &t
			}
		}
	}
	if err := h.writeHostedStatuses(ctx, apex, statuses); err != nil {
		return statuses, err
	}
	return statuses, nil
}

// writeHostedStatuses replaces the hosted entries (entries of zone apex) of
// every record set in statuses and keeps the entries of its other zones.
func (h *Hub) writeHostedStatuses(ctx context.Context, apex string, statuses map[types.NamespacedName][]crd.RecordStatus) error {
	for key, recs := range statuses {
		var rs crd.DNSRecordSet
		if err := h.c.Get(ctx, key, &rs); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get record set %s: %w", key, err)
		}
		merged := make([]crd.RecordStatus, 0, len(rs.Status.Records)+len(recs))
		prior := map[string]crd.RecordStatus{}
		for _, cur := range rs.Status.Records {
			if normalizeName(cur.Zone) != normalizeName(apex) {
				merged = append(merged, cur)
				continue
			}
			prior[recKey(cur.Name, cur.Type)] = cur
		}
		// An unchanged record keeps the time it was last written, so a sync
		// that sends nothing does not change the status.
		for i := range recs {
			if old, ok := prior[recKey(recs[i].Name, recs[i].Type)]; ok && recs[i].State == crd.RecordStatePublished && recs[i].LastAppliedTime == nil && old.LastAppliedTime != nil {
				recs[i].LastAppliedTime = old.LastAppliedTime
			}
		}
		merged = append(merged, recs...)
		if err := h.patchSetRecords(ctx, key, merged); err != nil {
			return err
		}
	}
	return nil
}

func setStatuses(statuses map[types.NamespacedName][]crd.RecordStatus, state, reason string) {
	for k := range statuses {
		for i := range statuses[k] {
			s := &statuses[k][i]
			s.State = state
			s.Reason = reason
			s.AppliedValues = nil
			s.LastAppliedTime = nil
		}
	}
}

// soaOf converts the CRD SOA data to the wire form.
func soaOf(s crd.SOASpec) managerapi.SOA {
	return managerapi.SOA{
		MName:   s.MName,
		RName:   s.RName,
		Refresh: wireUint32(int64(s.Refresh)),
		Retry:   wireUint32(int64(s.Retry)),
		Expire:  wireUint32(int64(s.Expire)),
		Minimum: wireUint32(int64(s.Minimum)),
	}
}

// wireUint32 converts a value to the unsigned 32-bit wire form. Values below
// zero become zero and values above the range become the largest one.
func wireUint32(v int64) uint32 {
	if v >= 0 && v <= math.MaxUint32 {
		return uint32(v)
	}
	if v < 0 {
		return 0
	}
	return math.MaxUint32
}

// countInt32 converts a count to int32, capped at the largest value.
func countInt32(n int) int32 {
	if n >= 0 && n <= math.MaxInt32 {
		return int32(n)
	}
	if n < 0 {
		return 0
	}
	return math.MaxInt32
}

// contentEqual reports whether two hosted contents differ in anything but the serial.
func contentEqual(a, b managerapi.HostedZone) bool {
	if a.SOA != b.SOA || !sameStrings(a.NS, b.NS) || len(a.Records) != len(b.Records) {
		return false
	}
	for i := range a.Records {
		if !sameRecord(a.Records[i], b.Records[i]) {
			return false
		}
	}
	return true
}

func sameRecord(a, b managerapi.Record) bool {
	return a.Name == b.Name && a.Type == b.Type && a.TTL == b.TTL && sameStrings(a.Values, b.Values)
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// journalEntry records what changed between two contents at serial.
func journalEntry(serial int64, old, next []managerapi.Record) crd.JournalEntry {
	oldByKey := map[string]managerapi.Record{}
	for _, r := range old {
		oldByKey[recKey(r.Name, r.Type)] = r
	}
	nextByKey := map[string]managerapi.Record{}
	for _, r := range next {
		nextByKey[recKey(r.Name, r.Type)] = r
	}
	entry := crd.JournalEntry{Serial: serial}
	for _, r := range next {
		if prev, ok := oldByKey[recKey(r.Name, r.Type)]; !ok || !sameRecord(prev, r) {
			entry.Added = append(entry.Added, toSpec(r))
		}
	}
	for _, r := range old {
		if cur, ok := nextByKey[recKey(r.Name, r.Type)]; !ok || !sameRecord(cur, r) {
			entry.Removed = append(entry.Removed, toSpec(r))
		}
	}
	return entry
}

func toSpec(r managerapi.Record) crd.RecordSpec {
	return crd.RecordSpec{Name: r.Name, Type: r.Type, TTL: countInt32(r.TTL), Values: append([]string(nil), r.Values...)}
}

// wireJournal converts the journal kept in DNSZone.status to the wire form.
func wireJournal(journal []crd.JournalEntry) []managerapi.JournalEntry {
	if len(journal) == 0 {
		return nil
	}
	out := make([]managerapi.JournalEntry, 0, len(journal))
	for _, e := range journal {
		entry := managerapi.JournalEntry{Serial: wireUint32(e.Serial)}
		for _, r := range e.Added {
			entry.Added = append(entry.Added, fromSpec(r))
		}
		for _, r := range e.Removed {
			entry.Removed = append(entry.Removed, fromSpec(r))
		}
		out = append(out, entry)
	}
	return out
}

func fromSpec(r crd.RecordSpec) managerapi.Record {
	return managerapi.Record{Name: r.Name, Type: r.Type, TTL: int(r.TTL), Values: append([]string(nil), r.Values...)}
}
