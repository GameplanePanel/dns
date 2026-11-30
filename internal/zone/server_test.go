package zone

import (
	"context"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// wrongSecret is a valid base64 secret that does not match testSecret.
const wrongSecret = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="

func TestAXFRWithValidKeyFromAllowedSecondary(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	rrs, err := f.transfer(dns.TypeAXFR, 0, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("AXFR with a valid key: %v", err)
	}
	if got := rrTypes(rrs); got != "SOA NS A SOA" {
		t.Fatalf("AXFR order = %q, want %q", got, "SOA NS A SOA")
	}
	if soa, ok := rrs[0].(*dns.SOA); !ok || soa.Serial != 2026112901 {
		t.Fatalf("first RR = %v, want SOA serial 2026112901", rrs[0])
	}
}

func TestAXFRWithoutKeyIsRefused(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	if rrs, err := f.transfer(dns.TypeAXFR, 0, "", ""); err == nil {
		t.Fatalf("AXFR without a key returned %d RRs, want refusal", len(rrs))
	}
}

func TestAXFRWithWrongKeyIsRefused(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	if rrs, err := f.transfer(dns.TypeAXFR, 0, testKeyName, wrongSecret); err == nil {
		t.Fatalf("AXFR with a wrong secret returned %d RRs, want refusal", len(rrs))
	}
	if rrs, err := f.transfer(dns.TypeAXFR, 0, "other-key.example.net.", testSecret); err == nil {
		t.Fatalf("AXFR with an unknown key name returned %d RRs, want refusal", len(rrs))
	}
}

func TestAXFRFromOutsideAllowedCIDRIsRefused(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	// Loopback is 127.0.0.1; the allowed secondary is elsewhere.
	f := newFixture(t, "10.20.0.0/16", &content)

	if rrs, err := f.transfer(dns.TypeAXFR, 0, testKeyName, testSecret); err == nil {
		t.Fatalf("AXFR from a source outside the CIDR returned %d RRs, want refusal", len(rrs))
	}
	r, err := f.exchange("example.net.", dns.TypeSOA, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("SOA query: %v", err)
	}
	if r.Rcode != dns.RcodeRefused {
		t.Fatalf("SOA from a source outside the CIDR: rcode %s, want REFUSED", dns.RcodeToString[r.Rcode])
	}
}

func TestSOAQueryFromAllowedSecondary(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	r, err := f.exchange("example.net.", dns.TypeSOA, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("SOA query: %v", err)
	}
	if r.Rcode != dns.RcodeSuccess || len(r.Answer) != 1 {
		t.Fatalf("SOA query: rcode %s, %d answers", dns.RcodeToString[r.Rcode], len(r.Answer))
	}
	if soa, ok := r.Answer[0].(*dns.SOA); !ok || soa.Serial != 2026112901 {
		t.Fatalf("SOA answer = %v, want serial 2026112901", r.Answer[0])
	}
}

func TestNormalQueriesAreRefused(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	// Plain A query from an unsigned client.
	r, err := f.exchange("mc.example.net.", dns.TypeA, "", "")
	if err != nil {
		t.Fatalf("A query: %v", err)
	}
	if r.Rcode != dns.RcodeRefused {
		t.Fatalf("A query rcode = %s, want REFUSED", dns.RcodeToString[r.Rcode])
	}
	// A query even when signed by an allowed secondary: normal queries never answer.
	r, err = f.exchange("mc.example.net.", dns.TypeA, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("signed A query: %v", err)
	}
	if r.Rcode != dns.RcodeRefused {
		t.Fatalf("signed A query rcode = %s, want REFUSED", dns.RcodeToString[r.Rcode])
	}
}

func TestIXFRFromJournal(t *testing.T) {
	content := testContent(3, "192.0.2.10")
	content.Records = []managerapi.Record{{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.11"}}}
	content.Journal = []managerapi.JournalEntry{
		{Serial: 1, Added: []managerapi.Record{{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.10"}}}},
		{Serial: 2, Added: []managerapi.Record{{Name: "other.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.20"}}}},
		{Serial: 3, Removed: []managerapi.Record{{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.10"}}}, Added: []managerapi.Record{{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.11"}}}},
	}
	f := newFixture(t, "127.0.0.0/8", &content)

	rrs, err := f.transfer(dns.TypeIXFR, 2, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("IXFR from serial 2: %v", err)
	}
	// Current SOA, then old SOA (2), removed A, new SOA (3), added A, current SOA.
	if got := rrTypes(rrs); got != "SOA SOA A SOA A SOA" {
		t.Fatalf("IXFR order = %q, want %q", got, "SOA SOA A SOA A SOA")
	}
	if serial := rrs[1].(*dns.SOA).Serial; serial != 2 {
		t.Fatalf("old SOA serial = %d, want 2", serial)
	}
}

func TestIXFRFallsBackToAXFR(t *testing.T) {
	content := testContent(3, "192.0.2.10")
	content.Journal = []managerapi.JournalEntry{
		{Serial: 2, Added: []managerapi.Record{{Name: "other.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.20"}}}},
		{Serial: 3, Added: []managerapi.Record{{Name: "x.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.21"}}}},
	}
	f := newFixture(t, "127.0.0.0/8", &content)

	// Serial 1 is not in the journal: the answer is the full zone.
	rrs, err := f.transfer(dns.TypeIXFR, 1, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("IXFR from unknown serial: %v", err)
	}
	if got := rrTypes(rrs); got != "SOA NS A SOA" {
		t.Fatalf("fallback order = %q, want AXFR %q", got, "SOA NS A SOA")
	}
}

func TestIXFRUpToDateReturnsOnlySOA(t *testing.T) {
	content := testContent(3, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	rrs, err := f.transfer(dns.TypeIXFR, 3, testKeyName, testSecret)
	if err != nil {
		t.Fatalf("IXFR at current serial: %v", err)
	}
	if got := rrTypes(rrs); got != "SOA" {
		t.Fatalf("up-to-date IXFR = %q, want SOA", got)
	}
}

func TestNotifyOnSerialIncrease(t *testing.T) {
	f := newFixture(t, "127.0.0.1/32", nil)

	// The fake secondary listens on the port the notifier uses, on loopback.
	secondaryAddr := freeLoopbackAddr(t)
	f.notify.port = portOf(t, secondaryAddr)
	notified := make(chan uint32, 4)
	secondary := &dns.Server{
		Addr:         secondaryAddr,
		Net:          "udp",
		TsigProvider: f.keys,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			if r.Opcode != dns.OpcodeNotify || r.IsTsig() == nil || w.TsigStatus() != nil {
				return
			}
			if len(r.Question) == 1 {
				notified <- 1
			}
			m := new(dns.Msg)
			m.SetReply(r)
			m.SetTsig(r.IsTsig().Hdr.Name, dns.HmacSHA256, 300, time.Now().Unix())
			_ = w.WriteMsg(m)
		}),
	}
	go func() { _ = secondary.ListenAndServe() }()
	t.Cleanup(func() { _ = secondary.Shutdown() })
	time.Sleep(100 * time.Millisecond)

	ctx := context.Background()
	if _, err := f.manager.PutHosted(ctx, testApex, testContent(2026112901, "192.0.2.10")); err != nil {
		t.Fatalf("PutHosted: %v", err)
	}
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		t.Fatal("no NOTIFY after the serial increased")
	}

	// The same serial again is not a change, so no NOTIFY.
	if _, err := f.manager.PutHosted(ctx, testApex, testContent(2026112901, "192.0.2.10")); err != nil {
		t.Fatalf("PutHosted repeat: %v", err)
	}
	select {
	case <-notified:
		t.Fatal("NOTIFY sent without a serial increase")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestNonQueryOpcodeIsRefused(t *testing.T) {
	content := testContent(2026112901, "192.0.2.10")
	f := newFixture(t, "127.0.0.0/8", &content)

	// A signed UPDATE from an allowed secondary, with the SOA question a query would carry.
	m := new(dns.Msg)
	m.SetQuestion("example.net.", dns.TypeSOA)
	m.Opcode = dns.OpcodeUpdate
	m.SetTsig(testKeyName, dns.HmacSHA256, 300, time.Now().Unix())
	c := &dns.Client{Net: "udp", Timeout: 2 * time.Second, TsigSecret: map[string]string{testKeyName: testSecret}}
	r, _, err := c.Exchange(m, f.addr)
	if err != nil {
		t.Fatalf("UPDATE message: %v", err)
	}
	if r.Rcode != dns.RcodeRefused {
		t.Fatalf("UPDATE message rcode = %s, want REFUSED", dns.RcodeToString[r.Rcode])
	}
}
