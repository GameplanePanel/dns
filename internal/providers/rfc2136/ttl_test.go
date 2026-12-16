package rfc2136

import (
	"math"
	"testing"

	"github.com/miekg/dns"
)

// A record whose TTL does not fit the protocol's int32 fails the zone read
// instead of reaching the hub with a wrapped-around TTL.
func TestGetRecordsRefusesOutOfRangeTTL(t *testing.T) {
	addr, ms := startServer(t, testSecret)
	rr := &dns.A{
		Hdr: dns.RR_Header{Name: "play." + testOrigin + ".", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: math.MaxInt32 + 1},
		A:   []byte{198, 51, 100, 7},
	}
	ms.mu.Lock()
	ms.sets[setKeyOf(rr)] = []dns.RR{rr}
	ms.mu.Unlock()

	c, err := New(testOrigin, credsFor(addr, testSecret))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if recs, err := c.GetRecords(t.Context()); err == nil {
		t.Fatalf("GetRecords = %+v, want an out-of-range TTL error", recs)
	}

	rr.Hdr.Ttl = 300
	if _, err := c.GetRecords(t.Context()); err != nil {
		t.Fatalf("GetRecords with a normal TTL: %v", err)
	}
}
