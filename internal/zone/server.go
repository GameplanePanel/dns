package zone

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/miekg/dns"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// maxRRsPerMessage bounds the RRs in one transfer message.
const maxRRsPerMessage = 100

// Server is the hidden primary's DNS listener (FR-016, FR-019). It answers SOA
// queries and AXFR/IXFR only from an allowed secondary: the source address must
// be inside one of the zone's secondaries[].address CIDRs and the request must
// carry a valid TSIG signed with that secondary's key. Every other request is
// refused and logged, so the zone manager never answers public queries.
type Server struct {
	zones client.Reader
	store *Store
	keys  *Keyring
	log   *slog.Logger
}

// NewServer returns a server over the store, reading zone definitions from zones.
func NewServer(zones client.Reader, store *Store, keys *Keyring, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{zones: zones, store: store, keys: keys, log: log}
}

// headerResponseBit is the QR bit of the DNS header, set on responses.
const headerResponseBit = 1 << 15

// acceptMessage accepts every well-formed request so that ServeDNS refuses and
// logs it; the library default drops some opcodes with NOTIMP before the
// handler. Responses get no answer: a REFUSED reply is itself a response, so
// two servers could answer each other forever.
func acceptMessage(h dns.Header) dns.MsgAcceptAction {
	if h.Bits&headerResponseBit != 0 {
		return dns.MsgIgnore
	}
	return dns.MsgAccept
}

// Serve listens on addr over UDP and TCP until ctx is done.
func (s *Server) Serve(ctx context.Context, addr string) error {
	udp := &dns.Server{Addr: addr, Net: "udp", Handler: s, TsigProvider: s.keys, MsgAcceptFunc: acceptMessage}
	tcp := &dns.Server{Addr: addr, Net: "tcp", Handler: s, TsigProvider: s.keys, MsgAcceptFunc: acceptMessage}
	errs := make(chan error, 2)
	go func() { errs <- udp.ListenAndServe() }()
	go func() { errs <- tcp.ListenAndServe() }()
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errs:
	}
	for _, srv := range []*dns.Server{udp, tcp} {
		if err := srv.Shutdown(); err != nil {
			s.log.Warn("zone DNS listener shutdown", "error", err)
		}
	}
	if serveErr != nil {
		return fmt.Errorf("serve zone DNS on %s: %w", addr, serveErr)
	}
	return nil
}

// ServeDNS implements dns.Handler.
func (s *Server) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	src, ok := sourceAddr(w.RemoteAddr())
	if !ok {
		s.refuse(w, r, "", "", "", "unknown source address")
		return
	}
	if r.Opcode != dns.OpcodeQuery {
		s.refuse(w, r, src.String(), "", "", "only standard queries are served")
		return
	}
	if len(r.Question) != 1 {
		s.refuse(w, r, src.String(), "", "", "question count is not one")
		return
	}
	q := r.Question[0]
	apex := dnsname.Canonical(q.Name)
	qtype := dns.TypeToString[q.Qtype]
	switch q.Qtype {
	case dns.TypeSOA, dns.TypeAXFR, dns.TypeIXFR:
	default:
		s.refuse(w, r, src.String(), apex, qtype, "query type is not served to anyone")
		return
	}

	tsig := r.IsTsig()
	if tsig == nil || w.TsigStatus() != nil {
		s.refuse(w, r, src.String(), apex, qtype, "request has no valid TSIG")
		return
	}
	keyName := dns.CanonicalName(tsig.Hdr.Name)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	zoneDef, err := findHostedZone(ctx, s.zones, apex)
	if err != nil {
		s.log.Error("zone lookup failed", "zone", apex, "error", err)
		s.refuse(w, r, src.String(), apex, qtype, "zone lookup failed")
		return
	}
	if zoneDef == nil {
		s.refuse(w, r, src.String(), apex, qtype, "zone is not a hosted zone of this cluster")
		return
	}
	if !s.allowed(zoneDef, src, keyName) {
		s.refuse(w, r, src.String(), apex, qtype, "source address or TSIG key is not an allowed secondary")
		return
	}
	hz, ok := s.store.Get(apex)
	if !ok {
		s.refuse(w, r, src.String(), apex, qtype, "zone has no content yet")
		return
	}

	switch q.Qtype {
	case dns.TypeSOA:
		s.serveSOA(w, r, tsig, apex, hz)
	case dns.TypeAXFR:
		if isUDP(w) {
			s.refuse(w, r, src.String(), apex, qtype, "AXFR needs TCP")
			return
		}
		s.serveAXFR(w, r, src, apex, hz)
	case dns.TypeIXFR:
		if isUDP(w) {
			// RFC 1995 lets a server ask for the retry over TCP with TC.
			m := new(dns.Msg)
			m.SetReply(r)
			m.Truncated = true
			m.Authoritative = true
			// RFC 8945: the reply to a signed request is signed. A secondary
			// drops an unsigned one and never retries over TCP.
			m.SetTsig(tsig.Hdr.Name, tsig.Algorithm, tsig.Fudge, time.Now().Unix())
			s.write(w, m)
			return
		}
		s.serveIXFR(w, r, src, apex, hz)
	}
}

func (s *Server) serveSOA(w dns.ResponseWriter, r *dns.Msg, tsig *dns.TSIG, apex string, hz managerapi.HostedZone) {
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true
	m.Answer = []dns.RR{SOARR(apex, hz.SOA, hz.Serial)}
	m.SetTsig(tsig.Hdr.Name, tsig.Algorithm, tsig.Fudge, time.Now().Unix())
	s.write(w, m)
}

func (s *Server) serveAXFR(w dns.ResponseWriter, r *dns.Msg, src netip.Addr, apex string, hz managerapi.HostedZone) {
	rrs, err := BuildRRs(apex, hz)
	if err != nil {
		s.log.Error("build zone for AXFR failed", "zone", apex, "error", err)
		s.refuse(w, r, src.String(), apex, "AXFR", "zone content cannot be built")
		return
	}
	s.log.Info("zone transfer served", "zone", apex, "type", "AXFR", "serial", hz.Serial, "source", src.String())
	s.stream(w, r, rrs)
}

func (s *Server) serveIXFR(w dns.ResponseWriter, r *dns.Msg, src netip.Addr, apex string, hz managerapi.HostedZone) {
	from, ok := requestSerial(r)
	if !ok {
		s.serveAXFR(w, r, src, apex, hz)
		return
	}
	rrs, covered, err := IXFRRRs(apex, hz, from)
	if err != nil {
		s.log.Error("build zone for IXFR failed", "zone", apex, "error", err)
		s.refuse(w, r, src.String(), apex, "IXFR", "zone content cannot be built")
		return
	}
	if !covered {
		s.log.Info("IXFR not covered by the journal, falling back to AXFR", "zone", apex, "from", from, "serial", hz.Serial)
		s.serveAXFR(w, r, src, apex, hz)
		return
	}
	s.log.Info("zone transfer served", "zone", apex, "type", "IXFR", "from", from, "serial", hz.Serial, "source", src.String())
	s.stream(w, r, rrs)
}

// stream sends rrs as one transfer, chunked into messages that keep the order.
func (s *Server) stream(w dns.ResponseWriter, r *dns.Msg, rrs []dns.RR) {
	ch := make(chan *dns.Envelope)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(ch)
		for _, chunk := range chunkRRs(rrs, maxRRsPerMessage) {
			select {
			case ch <- &dns.Envelope{RR: chunk}:
			case <-done:
				return
			}
		}
	}()
	var t dns.Transfer
	if err := t.Out(w, r, ch); err != nil {
		s.log.Error("zone transfer failed", "error", err)
	}
}

func (s *Server) write(w dns.ResponseWriter, m *dns.Msg) {
	if err := w.WriteMsg(m); err != nil {
		s.log.Error("write DNS response failed", "error", err)
	}
}

// refuse answers REFUSED and logs the reason. It names the source, the query
// and the reason, never key material. The reply is signed when the request had
// a valid TSIG (RFC 8945).
func (s *Server) refuse(w dns.ResponseWriter, r *dns.Msg, src, name, qtype, reason string) {
	s.log.Warn("DNS request refused", "source", src, "name", name, "type", qtype, "reason", reason)
	m := new(dns.Msg)
	m.SetRcode(r, dns.RcodeRefused)
	if tsig := r.IsTsig(); tsig != nil && w.TsigStatus() == nil {
		m.SetTsig(tsig.Hdr.Name, tsig.Algorithm, tsig.Fudge, time.Now().Unix())
	}
	s.write(w, m)
}

// allowed reports whether src with key keyName is one of the zone's
// secondaries: src inside its CIDR and the key is the one its Secret holds.
func (s *Server) allowed(dz *crd.DNSZone, src netip.Addr, keyName string) bool {
	if dz.Spec.Hosted == nil {
		return false
	}
	for _, sec := range dz.Spec.Hosted.Secondaries {
		prefix, err := parseSecondary(sec.Address)
		if err != nil || !prefix.Contains(src) {
			continue
		}
		key, ok := s.keys.byRefKey(sec.TSIGSecretRef)
		if ok && key.name == keyName {
			return true
		}
	}
	return false
}

// isUDP reports whether the request arrived over UDP.
func isUDP(w dns.ResponseWriter) bool {
	return strings.HasPrefix(w.RemoteAddr().Network(), "udp")
}

// requestSerial returns the serial of the SOA in the authority section of an
// IXFR request.
func requestSerial(r *dns.Msg) (uint32, bool) {
	for _, rr := range r.Ns {
		if soa, ok := rr.(*dns.SOA); ok {
			return soa.Serial, true
		}
	}
	return 0, false
}

// sourceAddr returns the IP of a UDP or TCP peer, unmapped.
func sourceAddr(a net.Addr) (netip.Addr, bool) {
	var ip net.IP
	switch v := a.(type) {
	case *net.UDPAddr:
		ip = v.IP
	case *net.TCPAddr:
		ip = v.IP
	default:
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// parseSecondary reads a secondaries[].address value. A bare address counts as
// a single host. The prefix keeps the address as written, so Addr is the host
// address that NOTIFY is sent to.
func parseSecondary(address string) (netip.Prefix, error) {
	if strings.Contains(address, "/") {
		p, err := netip.ParsePrefix(address)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("parse secondary CIDR %q: %w", address, err)
		}
		return p, nil
	}
	a, err := netip.ParseAddr(address)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("parse secondary address %q: %w", address, err)
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// findHosted returns the hosted zone with apex from zones, or nil.
func findHosted(zones []crd.DNSZone, apex string) *crd.DNSZone {
	for i := range zones {
		if dnsname.Canonical(zones[i].Spec.Zone) == dnsname.Canonical(apex) {
			return &zones[i]
		}
	}
	return nil
}

// findHostedZone returns the hosted DNSZone with apex, or nil when there is none.
func findHostedZone(ctx context.Context, zones client.Reader, apex string) (*crd.DNSZone, error) {
	list, err := listHosted(ctx, zones)
	if err != nil {
		return nil, err
	}
	return findHosted(list, apex), nil
}
