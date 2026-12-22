package zone

import (
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestAcceptMessageIgnoresResponses(t *testing.T) {
	query := dns.Header{Bits: uint16(dns.OpcodeUpdate) << 11}
	if got := acceptMessage(query); got != dns.MsgAccept {
		t.Fatalf("request: action %d, want MsgAccept", got)
	}
	response := dns.Header{Bits: query.Bits | 1<<15}
	if got := acceptMessage(response); got != dns.MsgIgnore {
		t.Fatalf("response: action %d, want MsgIgnore", got)
	}
}

func TestResponsePacketGetsNoReply(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	m := new(dns.Msg)
	m.SetQuestion("example.net.", dns.TypeSOA)
	m.Response = true
	c := &dns.Client{Net: "udp", Timeout: 300 * time.Millisecond}
	if r, _, err := c.Exchange(m, f.addr); err == nil {
		t.Fatalf("a response was answered with %s", dns.RcodeToString[r.Rcode])
	}
}

func TestTruncatedIXFRReplyIsSigned(t *testing.T) {
	content := testContent(3, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	// The client checks the MAC of a signed reply; an unsigned one has no TSIG.
	r, err := f.exchange("example.net.", dns.TypeIXFR, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("IXFR over UDP: %v", err)
	}
	if !r.Truncated || r.IsTsig() == nil {
		t.Fatalf("IXFR over UDP: truncated %t, signed %t, want both", r.Truncated, r.IsTsig() != nil)
	}
}

func TestRefusedReplyToSignedRequestIsSigned(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	r, err := f.exchange("mc.example.net.", dns.TypeA, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("signed A query: %v", err)
	}
	// The A query is refused before the TSIG is used for anything else.
	if r.Rcode != dns.RcodeRefused || r.IsTsig() == nil {
		t.Fatalf("rcode %s, signed %t, want a signed REFUSED", dns.RcodeToString[r.Rcode], r.IsTsig() != nil)
	}
}
