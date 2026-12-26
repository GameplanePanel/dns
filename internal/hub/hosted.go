package hub

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// getMemo returns the remembered content of a hosted zone.
func (h *Hub) getMemo(apex string) (hostedMemo, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.hosted[apex]
	return m, ok
}

// setMemo remembers the content a hosted zone's manager just accepted. It
// settles any earlier content whose answer was lost.
func (h *Hub) setMemo(apex string, m hostedMemo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hosted[apex] = m
	delete(h.unconfirmed, apex)
}

// getUnconfirmed returns the last content sent to a hosted zone whose answer
// was lost, if no content was accepted since.
func (h *Hub) getUnconfirmed(apex string) (hostedMemo, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.unconfirmed[apex]
	return m, ok
}

// setUnconfirmed remembers a content that was sent without getting an answer.
func (h *Hub) setUnconfirmed(apex string, m hostedMemo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unconfirmed[apex] = m
}

// hostedMemo is the last zone content the hub sent to the zone manager, and
// the journal it saved with it. The hub keeps it in memory: after a restart the
// first sync sends content with a new serial and resets the journal, so IXFR
// falls back to AXFR. While the hub runs, the memo is never older than the
// zone status it wrote, and it is newer than a status read from a cache that
// has not seen that write yet.
type hostedMemo struct {
	last    managerapi.HostedZone
	journal []crd.JournalEntry
}

// holdsHosted reports whether rs is the current holder of record name/type in
// hosted zone apex: its status says the record is published, or was published
// and is waiting (paused zone, zone manager not accepting content).
func holdsHosted(rs *crd.DNSRecordSet, apex, name, recordType string) (*metav1.Time, bool) {
	k := recKey(name, recordType)
	for i := range rs.Status.Records {
		st := &rs.Status.Records[i]
		if dnsname.Canonical(st.Zone) != dnsname.Canonical(apex) || recKey(st.Name, st.Type) != k {
			continue
		}
		if st.State == crd.RecordStatePublished || (st.State == crd.RecordStatePending && st.LastAppliedTime != nil) {
			return st.LastAppliedTime, true
		}
	}
	return nil, false
}

// holdsHostedAddress reports whether rs holds an address record (A or AAAA)
// at name in hosted zone apex.
func holdsHostedAddress(rs *crd.DNSRecordSet, apex, name string) bool {
	_, a := holdsHosted(rs, apex, name, recordA)
	_, aaaa := holdsHosted(rs, apex, name, recordAAAA)
	return a || aaaa
}

// refusedBy is the reason shown on a record that lost its name to winner.
func refusedBy(winner *crd.DNSRecordSet) string {
	if winner.Spec.Owner.Kind == crd.OwnerKindAdmin {
		return "Not published: name is set by an admin record"
	}
	return "Not published: name owned by server " + winner.Spec.Owner.Name
}

// hostedClaim is one record set asking for one name and type in a hosted zone.
type hostedClaim struct {
	set  *crd.DNSRecordSet
	held bool
}

// beats reports whether claim a gets the name before claim b: an Admin record
// set first, then the set that already holds the name, then the older set,
// then the first by namespace and name.
func (a hostedClaim) beats(b hostedClaim) bool {
	aAdmin := a.set.Spec.Owner.Kind == crd.OwnerKindAdmin
	bAdmin := b.set.Spec.Owner.Kind == crd.OwnerKindAdmin
	if aAdmin != bAdmin {
		return aAdmin
	}
	if a.held != b.held {
		return a.held
	}
	return cmp.Or(
		a.set.CreationTimestamp.Compare(b.set.CreationTimestamp.Time),
		cmp.Compare(a.set.Namespace, b.set.Namespace),
		cmp.Compare(a.set.Name, b.set.Name),
	) < 0
}

// buildHosted returns the records a hosted zone serves and the per-record
// status of every record set routed to it (spec 046, FR-015, FR-019a).
// Admin record sets win over GameServer record sets of the same name and type.
// Otherwise the set that already holds a name keeps it (spec 046, Edge Cases:
// "the first owner keeps it"), so a set that asks for the name later never
// replaces it. When no set holds the name yet, the oldest set wins, then the
// first by namespace and name.
//
// The address records of a name (A and AAAA) go to one set: a server cannot
// add an AAAA record next to the A record of another server or of an admin.
// Admin record sets may share a name between them, one type each.
//
// A record the zone manager would refuse gets a reason of its own and is left
// out, because the zone manager refuses the whole zone for one bad record. A
// server's SRV record is served only under a hostname the server holds or may
// share (see sharedHost).
func buildHosted(z *crd.DNSZone, zones []crd.DNSZone, sets []crd.DNSRecordSet, adminNamespace string) ([]managerapi.Record, map[types.NamespacedName][]crd.RecordStatus) {
	ordered := slices.Clone(sets)
	slices.SortStableFunc(ordered, func(a, b crd.DNSRecordSet) int {
		aAdmin := a.Spec.Owner.Kind == crd.OwnerKindAdmin
		bAdmin := b.Spec.Owner.Kind == crd.OwnerKindAdmin
		if aAdmin != bAdmin {
			if aAdmin {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	inZone := func(rs *crd.DNSRecordSet, name string) bool {
		zz := zoneFor(rs, name, zones)
		return zz != nil && dnsname.Canonical(zz.Spec.Zone) == dnsname.Canonical(z.Spec.Zone)
	}
	// Admin record sets count only in the release namespace; one made
	// elsewhere is refused with a reason instead of staying Pending.
	misplaced := func(rs *crd.DNSRecordSet) bool {
		return rs.Spec.Owner.Kind == crd.OwnerKindAdmin && rs.Namespace != adminNamespace
	}

	claims := func(visit func(rs *crd.DNSRecordSet, rec crd.RecordSpec)) {
		for i := range ordered {
			rs := &ordered[i]
			if !rs.DeletionTimestamp.IsZero() || misplaced(rs) {
				continue
			}
			for _, rec := range rs.Spec.Records {
				if !inZone(rs, rec.Name) {
					continue
				}
				if rec, reason := checkedHostedRecord(rs, z, rec); reason == "" {
					visit(rs, rec)
				}
			}
		}
	}
	// First pass: which set gets the address records of each name.
	addressOwners := map[string]hostedClaim{}
	claims(func(rs *crd.DNSRecordSet, rec crd.RecordSpec) {
		if !isAddress(rec.Type) {
			return
		}
		name := dnsname.Canonical(rec.Name)
		c := hostedClaim{set: rs, held: holdsHostedAddress(rs, z.Spec.Zone, rec.Name)}
		if cur, ok := addressOwners[name]; !ok || (cur.set != rs && c.beats(cur)) {
			addressOwners[name] = c
		}
	})
	// addressTaken returns the set that keeps rs from publishing an address
	// record at name, or nil.
	addressTaken := func(rs *crd.DNSRecordSet, rec crd.RecordSpec) *crd.DNSRecordSet {
		if !isAddress(rec.Type) {
			return nil
		}
		owner := addressOwners[dnsname.Canonical(rec.Name)].set
		bothAdmin := rs.Spec.Owner.Kind == crd.OwnerKindAdmin && owner.Spec.Owner.Kind == crd.OwnerKindAdmin
		if owner == rs || bothAdmin {
			return nil
		}
		return owner
	}
	winners := map[string]hostedClaim{}
	claim := func(rs *crd.DNSRecordSet, rec crd.RecordSpec) {
		k := recKey(rec.Name, rec.Type)
		_, held := holdsHosted(rs, z.Spec.Zone, rec.Name, rec.Type)
		c := hostedClaim{set: rs, held: held}
		if cur, ok := winners[k]; !ok || (cur.set != rs && c.beats(cur)) {
			winners[k] = c
		}
	}
	// Second pass: who gets each name and address type.
	claims(func(rs *crd.DNSRecordSet, rec crd.RecordSpec) {
		if isAddress(rec.Type) && addressTaken(rs, rec) == nil {
			claim(rs, rec)
		}
	})
	// srvRefused returns why a server's SRV record is not served under its
	// hostname, or "". It needs the address winners of the second pass.
	srvRefused := func(rs *crd.DNSRecordSet, rec crd.RecordSpec) string {
		if rec.Type != recordSRV || rs.Spec.Owner.Kind != crd.OwnerKindGameServer {
			return ""
		}
		for _, v := range rec.Values {
			host, ok := srvTarget(v)
			if !ok || !inZone(rs, host) {
				continue
			}
			if reason := sharedHost(rs, host, addressOwners[host].set, winners); reason != "" {
				return reason
			}
		}
		return ""
	}
	// Third pass: who gets each name of the other types.
	claims(func(rs *crd.DNSRecordSet, rec crd.RecordSpec) {
		if !isAddress(rec.Type) && srvRefused(rs, rec) == "" {
			claim(rs, rec)
		}
	})

	served := map[string]bool{}
	var recs []managerapi.Record
	statuses := map[types.NamespacedName][]crd.RecordStatus{}

	for i := range ordered {
		rs := &ordered[i]
		if !rs.DeletionTimestamp.IsZero() {
			continue
		}
		key := keyOf(rs)
		for _, rec := range rs.Spec.Records {
			if !inZone(rs, rec.Name) {
				continue
			}
			st := crd.RecordStatus{Name: rec.Name, Type: rec.Type, Zone: z.Spec.Zone}
			k := recKey(rec.Name, rec.Type)
			win := winners[k]
			rec, invalid := checkedHostedRecord(rs, z, rec)
			switch {
			case misplaced(rs):
				st.State = crd.RecordStateNotPublished
				st.Reason = "Not published: Admin record sets must be in the release namespace"
			case invalid != "":
				st.State = crd.RecordStateNotPublished
				st.Reason = invalid
			case srvRefused(rs, rec) != "":
				st.State = crd.RecordStateNotPublished
				st.Reason = srvRefused(rs, rec)
			case addressTaken(rs, rec) != nil:
				st.State = crd.RecordStateNotPublished
				st.Reason = refusedBy(addressTaken(rs, rec))
			case win.set != rs || served[k]:
				st.State = crd.RecordStateNotPublished
				st.Reason = refusedBy(win.set)
			default:
				served[k] = true
				recs = append(recs, hostedRecord(rs, z, rec))
				st.State = crd.RecordStatePublished
				st.AppliedValues = append([]string(nil), rec.Values...)
				// The time the holder was last written stays with it while
				// the record waits (paused zone, zone manager down), so the
				// next build still knows who holds the name.
				if applied, held := holdsHosted(rs, z.Spec.Zone, rec.Name, rec.Type); held && applied != nil {
					t := *applied
					st.LastAppliedTime = &t
				}
			}
			statuses[key] = append(statuses[key], st)
		}
	}
	slices.SortStableFunc(recs, func(a, b managerapi.Record) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type))
	})
	return recs, statuses
}

// sharedHost returns why server rs may not publish an SRV record at host in a
// hosted zone, or "" when it may. holder is the set that has the address
// records of host (nil when there is none) and winners the served records by
// name and type. The rule is the one provider zones apply (see hostReady): the
// server holds the hostname, or shares it with a server of its own namespace,
// or with an admin record, that has the same address.
func sharedHost(rs *crd.DNSRecordSet, host string, holder *crd.DNSRecordSet, winners map[string]hostedClaim) string {
	if holder == rs {
		return ""
	}
	own := ownAddresses(rs, host)
	noAddress := "Not published: no address record for " + host
	if holder == nil {
		// Nobody has an address record here. When the server asked for one, it
		// was refused, and the SRV record would point at nothing.
		if len(own) > 0 {
			return noAddress
		}
		return ""
	}
	if holder.Spec.Owner.Kind == crd.OwnerKindGameServer && holder.Namespace != rs.Namespace {
		return refusedBy(holder)
	}
	if len(own) == 0 {
		return noAddress
	}
	for _, t := range []string{recordA, recordAAAA} {
		values, wanted := own[t]
		if !wanted {
			continue
		}
		win, ok := winners[recKey(host, t)]
		switch {
		case !ok:
			return noAddress
		case sameSet(ownAddresses(win.set, host)[t], values):
		case win.set.Spec.Owner.Kind == crd.OwnerKindAdmin:
			return refusedBy(win.set)
		default:
			return "Not published: " + host + " points to server " + win.set.Spec.Owner.Name + "'s address"
		}
	}
	return ""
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

// numberHosted gives content its serial and journal. prev is the content and
// journal it follows (known is false when the hub does not have them), and
// prevSerial the highest serial the hub knows was stored.
//
// The zone manager may or may not hold a content whose answer was lost, and it
// refuses other content under the same serial. So that same content is sent
// again as it was, and any other content gets a higher serial.
//
// Lost answers are remembered in memory only. On the first sync after a hub
// start, the zone manager may therefore hold one content the hub does not know
// of, under the serial that follows prevSerial. That serial is skipped.
func (h *Hub) numberHosted(apex string, content managerapi.HostedZone, prevSerial int64, prev hostedMemo, known bool) (hostedMemo, error) {
	lost, unsure := h.getUnconfirmed(apex)
	if unsure && int64(lost.last.Serial) > prevSerial {
		if contentEqual(lost.last, content) {
			return lost, nil
		}
		prevSerial = int64(lost.last.Serial)
	}
	if !known && !unsure && prevSerial > 0 {
		// nextSerial and not prevSerial+1: the lost content may have been the
		// first one of a new day.
		prevSerial = h.nextSerial(prevSerial)
	}
	serial := h.nextSerial(prevSerial)
	if serial < 0 || serial > math.MaxUint32 {
		return hostedMemo{}, fmt.Errorf("hosted zone %s: serial %d is outside the wire range", apex, serial)
	}
	content.Serial = wireUint32(serial)

	// IXFR needs the previous content. Without it, when it is not certain
	// which content the zone manager served last, or when the SOA or NS data
	// changed, the journal restarts and transfers fall back to AXFR.
	var journal []crd.JournalEntry
	if known && !unsure && prev.last.SOA == content.SOA && slices.Equal(prev.last.NS, content.NS) {
		journal = append(journal, prev.journal...)
		journal = append(journal, journalEntry(serial, prev.last.Records, content.Records))
		if n := len(journal); n > maxJournal {
			journal = journal[n-maxJournal:]
		}
	}
	content.Journal = wireJournal(journal)
	return hostedMemo{last: content, journal: journal}, nil
}

// syncHosted sends the full content of hosted zone apex to its zone manager
// when it changed, bumping the serial and extending the journal. It writes the
// zone status and the status of every record set routed to the zone, and
// returns those record statuses. With drop, the zone is emptied (zone deletion).
func (h *Hub) syncHosted(ctx context.Context, apex string, drop bool) (map[types.NamespacedName][]crd.RecordStatus, error) {
	// The zone lock covers the reads too: two syncs of one zone (zone
	// controller, record set controller, health recovery) must not both build
	// on the same previous serial.
	unlock := h.lockZone(apex)
	defer unlock()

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
	// The status comes from the cache and can miss this hub's last write; the
	// memo cannot. Build on whichever is newer.
	prevSerial, prevJournal := z.Status.Serial, z.Status.Journal
	if known && int64(memo.last.Serial) > prevSerial {
		prevSerial, prevJournal = int64(memo.last.Serial), memo.journal
	}
	saveStatus := func(serial int64, journal []crd.JournalEntry) error {
		now := metav1.NewTime(h.now())
		owned := countInt32(len(recs))
		return h.patchZoneStatus(ctx, z.Name, func(s *crd.DNSZoneStatus) {
			s.Serial = serial
			s.Journal = journal
			s.OwnedRecords = owned
			s.LastSyncTime = &now
			s.State = crd.Connected
			s.Message = ""
		})
	}
	_, unsure := h.getUnconfirmed(apex)
	if known && !unsure && prevSerial != 0 && contentEqual(memo.last, content) {
		// The zone manager already holds this content. A status that is
		// behind it (its earlier write failed) is written again.
		if z.Status.Serial < int64(memo.last.Serial) {
			if err := saveStatus(int64(memo.last.Serial), memo.journal); err != nil {
				return statuses, err
			}
		}
		if err := h.writeHostedStatuses(ctx, apex, statuses); err != nil {
			return nil, err
		}
		return statuses, nil
	}

	next, err := h.numberHosted(apex, content, prevSerial, hostedMemo{last: memo.last, journal: prevJournal}, known)
	if err != nil {
		return nil, err
	}
	h.learnInstance(ctx, zoneManagerKey, m)
	resp, err := m.PutHosted(ctx, apex, next.last)
	if err != nil {
		if isUnreachable(err) {
			h.setUnconfirmed(apex, next)
		}
		h.noteFailure(apex, err)
		since := h.pendingSince(apex)
		setStatuses(statuses, crd.RecordStatePending, "Pending: zone manager not accepting content since "+since.UTC().Format(time.RFC3339))
		if werr := h.writeHostedStatuses(ctx, apex, statuses); werr != nil {
			return statuses, werr
		}
		return statuses, fmt.Errorf("put hosted zone %s: %w", apex, err)
	}
	if resp.Serial != next.last.Serial {
		return nil, fmt.Errorf("hosted zone %s: manager stored serial %d, want %d", apex, resp.Serial, next.last.Serial)
	}
	h.noteSuccess(apex)
	// Remember the content as soon as the zone manager holds it, before the
	// status write: if that write fails, the next sync still builds on this
	// serial (a changed content gets a higher one, and the same content
	// writes the status again), so no serial is ever reused.
	h.setMemo(apex, next)

	if err := saveStatus(int64(next.last.Serial), next.journal); err != nil {
		return statuses, err
	}
	now := metav1.NewTime(h.now())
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
			if dnsname.Canonical(cur.Zone) != dnsname.Canonical(apex) {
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

// setStatuses gives every record of statuses the same state and reason.
func setStatuses(statuses map[types.NamespacedName][]crd.RecordStatus, state, reason string) {
	for k := range statuses {
		for i := range statuses[k] {
			s := &statuses[k][i]
			s.State = state
			s.Reason = reason
			s.AppliedValues = nil
			// A record that waits keeps the time it was last written: it
			// marks the set as the holder of the name (see holdsHosted).
			if state != crd.RecordStatePending {
				s.LastAppliedTime = nil
			}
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
	if a.SOA != b.SOA || !slices.Equal(a.NS, b.NS) || len(a.Records) != len(b.Records) {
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
	return a.Name == b.Name && a.Type == b.Type && a.TTL == b.TTL && slices.Equal(a.Values, b.Values)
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
