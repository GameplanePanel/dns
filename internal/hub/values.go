package hub

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/zone"
)

// isAddress reports whether recordType is an address record type.
func isAddress(recordType string) bool {
	return recordType == recordA || recordType == recordAAAA
}

// canonicalAddress returns the one spelling of the address of an A or AAAA
// record. An IPv4 address written as IPv6 ("::ffff:192.0.2.1") is a valid A
// value. ok is false when value is not an address of that type.
func canonicalAddress(recordType, value string) (addr string, ok bool) {
	ip, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil || ip.Zone() != "" {
		return "", false
	}
	if recordType == recordA {
		ip = ip.Unmap()
	}
	if ip.Is4() != (recordType == recordA) {
		return "", false
	}
	return ip.String(), true
}

// checkedRecord returns rec with its addresses in their canonical spelling, or
// the reason it is not published when one is not an address of its type.
// Records of other types are returned as they are.
func checkedRecord(rec crd.RecordSpec) (checked crd.RecordSpec, reason string) {
	if !isAddress(rec.Type) {
		return rec, ""
	}
	values := make([]string, 0, len(rec.Values))
	for _, v := range rec.Values {
		addr, ok := canonicalAddress(rec.Type, v)
		if !ok {
			return rec, fmt.Sprintf("Not published: %q is not a valid address for an %s record", v, rec.Type)
		}
		if !slices.Contains(values, addr) {
			values = append(values, addr)
		}
	}
	rec.Values = values
	return rec, ""
}

// checkedHostedRecord is checkedRecord for hosted zone z. It also runs the
// zone manager's own check, because the zone manager refuses the whole zone
// when it refuses one record.
func checkedHostedRecord(rs *crd.DNSRecordSet, z *crd.DNSZone, rec crd.RecordSpec) (checked crd.RecordSpec, reason string) {
	rec, reason = checkedRecord(rec)
	if reason != "" {
		return rec, reason
	}
	if _, err := zone.RecordRRs(z.Spec.Zone, hostedRecord(rs, z, rec)); err != nil {
		msg := err.Error()
		var me *managerapi.Error
		if errors.As(err, &me) {
			msg = me.Message
		}
		return rec, "Not published: " + msg
	}
	return rec, ""
}

// hostedRecord returns rec as hosted zone z serves it.
func hostedRecord(rs *crd.DNSRecordSet, z *crd.DNSZone, rec crd.RecordSpec) managerapi.Record {
	return managerapi.Record{
		Name:   dnsname.Canonical(rec.Name),
		Type:   rec.Type,
		TTL:    recordTTL(rs, z, rec),
		Values: slices.Clone(rec.Values),
	}
}

// sameSet reports whether a and b hold the same values, ignoring order,
// duplicates, case and the spelling of IP addresses.
func sameSet(a, b []string) bool {
	ma, mb := valueSet(a), valueSet(b)
	if len(ma) == 0 || len(ma) != len(mb) {
		return false
	}
	for k := range ma {
		if !mb[k] {
			return false
		}
	}
	return true
}

func valueSet(vs []string) map[string]bool {
	out := make(map[string]bool, len(vs))
	for _, v := range vs {
		v = strings.ToLower(strings.TrimSpace(v))
		if ip, err := netip.ParseAddr(v); err == nil {
			v = ip.Unmap().String()
		}
		out[v] = true
	}
	return out
}
