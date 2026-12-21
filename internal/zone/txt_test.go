package zone

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// txtWireValue returns the bytes of the strings of a TXT RR as packed, joined.
func txtWireValue(t *testing.T, rr dns.RR) string {
	t.Helper()
	raw := new(dns.RFC3597)
	if err := raw.ToRFC3597(rr); err != nil {
		t.Fatalf("pack TXT: %v", err)
	}
	data, err := hex.DecodeString(raw.Rdata)
	if err != nil {
		t.Fatalf("decode rdata: %v", err)
	}
	var out strings.Builder
	for len(data) > 0 {
		n := int(data[0])
		out.Write(data[1 : 1+n])
		data = data[1+n:]
	}
	return out.String()
}

func TestTXTBackslashesReachTheWireAsEntered(t *testing.T) {
	values := []string{
		`a\b`,
		`\065`,
		`end\`,
		`say "hi"`,
		// A backslash as the last byte of the first 255-byte string.
		strings.Repeat("a", 254) + `\065` + strings.Repeat(`\`, 300),
	}
	for _, v := range values {
		rrs, err := RecordRRs(testApex, managerapi.Record{Name: "t.example.net", Type: "TXT", TTL: 60, Values: []string{v}})
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if got := txtWireValue(t, rrs[0]); got != v {
			t.Errorf("wire value = %q, want %q", got, v)
		}
	}
}
