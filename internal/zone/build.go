// Package zone is the hidden-primary zone manager of spec 046 (FR-015..FR-019):
// it holds the full content of each hosted zone, serves AXFR and IXFR to the
// zone's allowed secondaries only, and sends NOTIFY when the serial increases.
// It implements managerapi.Manager for hosted zones.
package zone

import (
	"fmt"
	"math"
	"strings"

	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// apexNSTTL is the TTL of the apex NS records, which the hub does not send.
const apexNSTTL = 3600

// maxTXTChunk is the longest string a TXT RR can carry on the wire.
const maxTXTChunk = 255

// servedTypes lists the record types a hosted zone can hold. SOA is managed by
// the zone itself and NS at the apex comes from the zone's nameservers.
var servedTypes = map[string]uint16{
	"A":     dns.TypeA,
	"AAAA":  dns.TypeAAAA,
	"CNAME": dns.TypeCNAME,
	"MX":    dns.TypeMX,
	"TXT":   dns.TypeTXT,
	"SRV":   dns.TypeSRV,
	"CAA":   dns.TypeCAA,
	"NS":    dns.TypeNS,
}

// invalid is the error for content the zone manager refuses to hold.
func invalid(format string, args ...any) error {
	return &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: fmt.Sprintf(format, args...)}
}

// ValidateSOA reports whether the SOA data can start a zone.
func ValidateSOA(soa managerapi.SOA) error {
	if _, ok := dns.IsDomainName(dns.Fqdn(dnsname.Canonical(soa.MName))); !ok || dnsname.Canonical(soa.MName) == "" {
		return fmt.Errorf("SOA mname %q is not a domain name", soa.MName)
	}
	if _, ok := dns.IsDomainName(dns.Fqdn(dnsname.Canonical(soa.RName))); !ok || dnsname.Canonical(soa.RName) == "" {
		return fmt.Errorf("SOA rname %q is not a domain name", soa.RName)
	}
	for name, v := range map[string]uint32{"refresh": soa.Refresh, "retry": soa.Retry, "expire": soa.Expire, "minimum": soa.Minimum} {
		if v == 0 {
			return fmt.Errorf("SOA %s must be positive", name)
		}
	}
	return nil
}

// SOARR returns the SOA record of zone apex with serial. Its TTL is the
// minimum field, as RFC 2308 section 3 describes for negative caching.
func SOARR(apex string, soa managerapi.SOA, serial uint32) dns.RR {
	return &dns.SOA{
		Hdr:     dns.RR_Header{Name: dns.Fqdn(apex), Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: soa.Minimum},
		Ns:      dns.Fqdn(dnsname.Canonical(soa.MName)),
		Mbox:    dns.Fqdn(dnsname.Canonical(soa.RName)),
		Serial:  serial,
		Refresh: soa.Refresh,
		Retry:   soa.Retry,
		Expire:  soa.Expire,
		Minttl:  soa.Minimum,
	}
}

// RecordRRs returns the RRs of one wire record. Each value becomes one RR.
// Records must lie inside zone apex; SOA records and CNAME records at the apex
// are refused.
func RecordRRs(apex string, r managerapi.Record) ([]dns.RR, error) {
	apex = dnsname.Canonical(apex)
	name := dnsname.Canonical(r.Name)
	if name == "" || !dns.IsSubDomain(dns.Fqdn(apex), dns.Fqdn(name)) {
		return nil, invalid("record %q is outside zone %s", r.Name, apex)
	}
	typ := strings.ToUpper(r.Type)
	if typ == "SOA" {
		return nil, invalid("record %s: SOA records are managed by the zone", r.Name)
	}
	rrtype, ok := servedTypes[typ]
	if !ok {
		return nil, invalid("record %s: type %q is not supported in a hosted zone", r.Name, r.Type)
	}
	if typ == "CNAME" && name == apex {
		return nil, invalid("record %s: a CNAME cannot sit at the zone apex", r.Name)
	}
	if r.TTL < 0 || r.TTL > math.MaxUint32 {
		return nil, invalid("record %s: TTL %d is out of range", r.Name, r.TTL)
	}
	if len(r.Values) == 0 {
		return nil, invalid("record %s %s has no values", r.Name, typ)
	}
	owner := dns.Fqdn(name)
	out := make([]dns.RR, 0, len(r.Values))
	for _, v := range r.Values {
		if strings.ContainsAny(v, "\r\n\x00") {
			return nil, invalid("record %s %s: value contains a control character", r.Name, typ)
		}
		if typ == "TXT" {
			out = append(out, &dns.TXT{
				Hdr: dns.RR_Header{Name: owner, Rrtype: rrtype, Class: dns.ClassINET, Ttl: uint32(r.TTL)},
				Txt: txtChunks(v),
			})
			continue
		}
		rr, err := dns.NewRR(fmt.Sprintf("%s %d IN %s %s", owner, r.TTL, typ, v))
		if err != nil {
			return nil, invalid("record %s %s: value %q: %v", r.Name, typ, v, err)
		}
		if rr.Header().Rrtype != rrtype {
			return nil, invalid("record %s %s: value %q parsed as another type", r.Name, typ, v)
		}
		out = append(out, rr)
	}
	return out, nil
}

// txtChunks splits a TXT value into strings of at most 255 bytes on the wire.
// The library reads a backslash in dns.TXT.Txt as the start of an escape, so
// each backslash is doubled, after the split so that no escape is cut in two.
func txtChunks(v string) []string {
	if v == "" {
		return []string{""}
	}
	var out []string
	for len(v) > maxTXTChunk {
		out = append(out, escapeTXT(v[:maxTXTChunk]))
		v = v[maxTXTChunk:]
	}
	return append(out, escapeTXT(v))
}

// escapeTXT writes s so that the library puts exactly its bytes on the wire.
func escapeTXT(s string) string {
	return strings.ReplaceAll(s, `\`, `\\`)
}

// nsRRs returns the apex NS records.
func nsRRs(apex string, names []string) []dns.RR {
	out := make([]dns.RR, 0, len(names))
	for _, n := range names {
		out = append(out, &dns.NS{
			Hdr: dns.RR_Header{Name: dns.Fqdn(apex), Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: apexNSTTL},
			Ns:  dns.Fqdn(dnsname.Canonical(n)),
		})
	}
	return out
}

// ValidateContent checks a full zone content, building the RRs of each record
// to do so. It is the check PutHosted runs before it stores anything.
func ValidateContent(apex string, hz managerapi.HostedZone) error {
	if dnsname.Canonical(apex) == "" {
		return invalid("zone name is empty")
	}
	if hz.Serial == 0 {
		return invalid("serial must be positive")
	}
	if err := ValidateSOA(hz.SOA); err != nil {
		return invalid("%v", err)
	}
	for _, n := range hz.NS {
		if _, ok := dns.IsDomainName(dns.Fqdn(dnsname.Canonical(n))); !ok || dnsname.Canonical(n) == "" {
			return invalid("nameserver %q is not a domain name", n)
		}
	}
	for _, r := range hz.Records {
		if _, err := RecordRRs(apex, r); err != nil {
			return err
		}
	}
	return nil
}

// BuildRRs returns the content of zone apex in AXFR order: the SOA, the apex NS
// records, every record, and the SOA again.
func BuildRRs(apex string, hz managerapi.HostedZone) ([]dns.RR, error) {
	apex = dnsname.Canonical(apex)
	soa := SOARR(apex, hz.SOA, hz.Serial)
	out := []dns.RR{soa}
	out = append(out, nsRRs(apex, hz.NS)...)
	for _, r := range hz.Records {
		rrs, err := RecordRRs(apex, r)
		if err != nil {
			return nil, err
		}
		out = append(out, rrs...)
	}
	return append(out, soa), nil
}

// IXFRRRs returns the RRs of an incremental transfer of zone apex from serial
// from to the content's serial, in RFC 1995 order: the current SOA, then for
// each journal change the old SOA, the removed RRs, the new SOA and the added
// RRs, and the current SOA last. ok is false when the journal does not hold
// from, so the caller falls back to AXFR.
func IXFRRRs(apex string, hz managerapi.HostedZone, from uint32) (rrs []dns.RR, ok bool, err error) {
	apex = dnsname.Canonical(apex)
	current := SOARR(apex, hz.SOA, hz.Serial)
	if from == hz.Serial {
		return []dns.RR{current}, true, nil
	}
	start := -1
	for i, e := range hz.Journal {
		if e.Serial == from {
			start = i
		}
	}
	if start < 0 || start+1 >= len(hz.Journal) || hz.Journal[len(hz.Journal)-1].Serial != hz.Serial {
		return nil, false, nil
	}
	out := []dns.RR{current}
	prev := from
	for _, change := range hz.Journal[start+1:] {
		out = append(out, SOARR(apex, hz.SOA, prev))
		for _, r := range change.Removed {
			removed, err := RecordRRs(apex, r)
			if err != nil {
				return nil, false, err
			}
			out = append(out, removed...)
		}
		out = append(out, SOARR(apex, hz.SOA, change.Serial))
		for _, r := range change.Added {
			added, err := RecordRRs(apex, r)
			if err != nil {
				return nil, false, err
			}
			out = append(out, added...)
		}
		prev = change.Serial
	}
	return append(out, current), true, nil
}

// chunkRRs splits rrs into messages of at most n RRs, keeping their order.
func chunkRRs(rrs []dns.RR, n int) [][]dns.RR {
	var out [][]dns.RR
	for len(rrs) > n {
		out = append(out, rrs[:n])
		rrs = rrs[n:]
	}
	if len(rrs) > 0 {
		out = append(out, rrs)
	}
	return out
}

// errNotHosted is returned by record calls on a hosted zone.
var errNotHosted = &managerapi.Error{Code: managerapi.CodeProviderError, Message: "hosted zones are managed through PutHosted"}
