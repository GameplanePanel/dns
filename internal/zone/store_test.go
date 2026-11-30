package zone

import (
	"strings"
	"testing"

	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestStorePutSerialRules(t *testing.T) {
	s := NewStore()
	first := testContent(2026112901, "192.0.2.10")

	changed, err := s.Put(testApex, first)
	if err != nil || !changed {
		t.Fatalf("first put: changed=%v err=%v, want changed", changed, err)
	}
	next := testContent(2026112902, "192.0.2.11")
	if changed, err := s.Put(testApex, next); err != nil || !changed {
		t.Fatalf("higher serial: changed=%v err=%v", changed, err)
	}
	if _, err := s.Put(testApex, first); err == nil {
		t.Fatal("lower serial was accepted")
	}
	clash := testContent(2026112902, "192.0.2.99")
	if _, err := s.Put(testApex, clash); err == nil {
		t.Fatal("same serial with different records was accepted")
	}
	if changed, err := s.Put(testApex, next); err != nil || changed {
		t.Fatalf("same serial and content: changed=%v err=%v, want no change", changed, err)
	}
	got, ok := s.Get(testApex)
	if !ok || got.Serial != 2026112902 {
		t.Fatalf("stored serial = %d ok=%v, want 2026112902", got.Serial, ok)
	}
}

func TestStorePutRejectsZeroSerialAndBadRecords(t *testing.T) {
	s := NewStore()
	zero := testContent(0, "192.0.2.10")
	if _, err := s.Put(testApex, zero); err == nil {
		t.Fatal("serial 0 was accepted")
	}
	bad := testContent(1, "not-an-address")
	if _, err := s.Put(testApex, bad); err == nil {
		t.Fatal("invalid A value was accepted")
	}
	if _, ok := s.Get(testApex); ok {
		t.Fatal("a refused content was stored")
	}
}

func TestRecordRRsRules(t *testing.T) {
	cases := []struct {
		name string
		rec  managerapi.Record
		ok   bool
	}{
		{"A ok", managerapi.Record{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.10"}}, true},
		{"AAAA ok", managerapi.Record{Name: "mc.example.net", Type: "AAAA", TTL: 300, Values: []string{"2001:db8::10"}}, true},
		{"MX ok", managerapi.Record{Name: "example.net", Type: "MX", TTL: 300, Values: []string{"10 mail.example.net."}}, true},
		{"SRV ok", managerapi.Record{Name: "_minecraft._tcp.mc.example.net", Type: "SRV", TTL: 300, Values: []string{"0 0 25565 mc.example.net."}}, true},
		{"CAA ok", managerapi.Record{Name: "example.net", Type: "CAA", TTL: 300, Values: []string{`0 issue "letsencrypt.org"`}}, true},
		{"TXT ok", managerapi.Record{Name: "example.net", Type: "TXT", TTL: 300, Values: []string{"v=spf1 -all"}}, true},
		{"SOA refused", managerapi.Record{Name: "example.net", Type: "SOA", TTL: 300, Values: []string{"x"}}, false},
		{"apex CNAME refused", managerapi.Record{Name: "example.net", Type: "CNAME", TTL: 300, Values: []string{"a.example.net."}}, false},
		{"outside zone refused", managerapi.Record{Name: "mc.example.org", Type: "A", TTL: 300, Values: []string{"192.0.2.10"}}, false},
		{"unknown type refused", managerapi.Record{Name: "mc.example.net", Type: "HINFO", TTL: 300, Values: []string{"x y"}}, false},
		{"no values refused", managerapi.Record{Name: "mc.example.net", Type: "A", TTL: 300}, false},
		{"control char refused", managerapi.Record{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{"192.0.2.10\n192.0.2.11"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RecordRRs(testApex, tc.rec)
			if tc.ok && err != nil {
				t.Fatalf("RecordRRs: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("RecordRRs accepted an invalid record")
			}
		})
	}
}

func TestTXTValueIsSplitIntoChunks(t *testing.T) {
	long := strings.Repeat("a", 600)
	rrs, err := RecordRRs(testApex, managerapi.Record{Name: "t.example.net", Type: "TXT", TTL: 60, Values: []string{long}})
	if err != nil {
		t.Fatalf("RecordRRs: %v", err)
	}
	txt, ok := rrs[0].(*dns.TXT)
	if !ok || len(txt.Txt) != 3 || len(txt.Txt[0]) != 255 || len(txt.Txt[2]) != 90 {
		t.Fatalf("TXT chunks = %v, want 255/255/90", rrs[0])
	}
}

func TestBuildRRsAndSOAValidation(t *testing.T) {
	hz := testContent(7, "192.0.2.10")
	rrs, err := BuildRRs(testApex, hz)
	if err != nil {
		t.Fatalf("BuildRRs: %v", err)
	}
	if got := rrTypes(rrs); got != "SOA NS A SOA" {
		t.Fatalf("BuildRRs = %q", got)
	}
	bad := hz.SOA
	bad.Refresh = 0
	if err := ValidateSOA(bad); err == nil {
		t.Fatal("SOA with zero refresh was accepted")
	}
}

func TestIXFRRRsBounds(t *testing.T) {
	hz := testContent(3, "192.0.2.10")
	hz.Journal = []managerapi.JournalEntry{{Serial: 2}, {Serial: 3}}
	if _, ok, err := IXFRRRs(testApex, hz, 1); err != nil || ok {
		t.Fatalf("serial not in journal: ok=%v err=%v, want fallback", ok, err)
	}
	if rrs, ok, err := IXFRRRs(testApex, hz, 3); err != nil || !ok || len(rrs) != 1 {
		t.Fatalf("serial equal to current: ok=%v rrs=%d err=%v", ok, len(rrs), err)
	}
	// A journal that does not end at the current serial cannot be trusted.
	hz.Journal = []managerapi.JournalEntry{{Serial: 2}, {Serial: 2}}
	if _, ok, _ := IXFRRRs(testApex, hz, 2); ok {
		t.Fatal("journal not ending at the current serial was used")
	}
}
