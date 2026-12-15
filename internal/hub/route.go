package hub

import (
	"strings"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
)

// Route returns the zone a record name belongs to: the zone whose apex is the
// longest suffix of name on a label boundary ("play.example.com" matches
// "example.com", not "ample.com"). Paused zones still match, because a paused
// zone is only frozen. It returns nil when no zone matches.
func Route(name string, zones []crd.DNSZone) *crd.DNSZone {
	n := dnsname.Canonical(name)
	var best *crd.DNSZone
	for i := range zones {
		apex := dnsname.Canonical(zones[i].Spec.Zone)
		if apex == "" {
			continue
		}
		if n != apex && !strings.HasSuffix(n, "."+apex) {
			continue
		}
		if best == nil || len(apex) > len(dnsname.Canonical(best.Spec.Zone)) {
			best = &zones[i]
		}
	}
	return best
}

// zoneFor returns the zone one record of rs is published into. Admin record
// sets name their zone in spec.zone; GameServer record sets are routed by name.
func zoneFor(rs *crd.DNSRecordSet, name string, zones []crd.DNSZone) *crd.DNSZone {
	if rs.Spec.Owner.Kind != crd.OwnerKindAdmin {
		return Route(name, zones)
	}
	return findZone(zones, rs.Spec.Zone)
}

// findZone returns the zone named apex, or nil.
func findZone(zones []crd.DNSZone, apex string) *crd.DNSZone {
	want := dnsname.Canonical(apex)
	for i := range zones {
		if dnsname.Canonical(zones[i].Spec.Zone) == want {
			return &zones[i]
		}
	}
	return nil
}
