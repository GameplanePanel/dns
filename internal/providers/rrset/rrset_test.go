package rrset

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestGroupMergesValuesPerNameAndType(t *testing.T) {
	recs := []libdns.Record{
		libdns.RR{Name: "play", Type: "a", TTL: 300 * time.Second, Data: "198.51.100.7"},
		libdns.RR{Name: "@", Type: "TXT", TTL: 60 * time.Second, Data: "hello"},
		libdns.RR{Name: "Play", Type: "A", TTL: 600 * time.Second, Data: "198.51.100.8"},
		libdns.RR{Name: "_mc._tcp", Type: "SRV", TTL: 300 * time.Second, Data: "0 5 25565 play.example.com."},
	}
	got, err := Group(recs, "example.com", nil)
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	want := []managerapi.Record{
		{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"198.51.100.7", "198.51.100.8"}},
		{Name: "example.com", Type: "TXT", TTL: 60, Values: []string{"hello"}},
		{Name: "_mc._tcp.example.com", Type: "SRV", TTL: 300, Values: []string{"0 5 25565 play.example.com."}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Group =\n%+v\nwant\n%+v", got, want)
	}
}

func TestGroupAppliesValueRewrite(t *testing.T) {
	recs := []libdns.Record{libdns.RR{Name: "www", Type: "CNAME", TTL: time.Minute, Data: "target.example.net."}}
	got, err := Group(recs, "example.com", func(typ, data string) string {
		if typ != "CNAME" {
			t.Errorf("value got type %q, want upper-case CNAME", typ)
		}
		return strings.TrimSuffix(data, ".")
	})
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	if len(got) != 1 || len(got[0].Values) != 1 || got[0].Values[0] != "target.example.net" {
		t.Fatalf("Group = %+v, want one value without the trailing dot", got)
	}
}

func TestGroupRefusesOutOfRangeTTL(t *testing.T) {
	recs := []libdns.Record{libdns.RR{Name: "x", Type: "A", TTL: -time.Second, Data: "198.51.100.7"}}
	if _, err := Group(recs, "example.com", nil); err == nil {
		t.Fatal("Group accepted a negative TTL")
	}
}

func TestGroupEmpty(t *testing.T) {
	got, err := Group(nil, "example.com", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("Group(nil) = %+v, %v; want an empty list", got, err)
	}
}

func TestTTLSecondsRange(t *testing.T) {
	if got, err := TTLSeconds(90 * time.Second); err != nil || got != 90 {
		t.Fatalf("TTLSeconds(90s) = %d, %v", got, err)
	}
	if _, err := TTLSeconds(-time.Second); err == nil {
		t.Fatal("TTLSeconds accepted a negative TTL")
	}
	if _, err := TTLSeconds(time.Duration(math.MaxInt32+1) * time.Second); err == nil {
		t.Fatal("TTLSeconds accepted a TTL above the int32 range")
	}
}

// Every record's TTL is checked, not only the first of each set.
func TestGroupRefusesOutOfRangeTTLOnLaterRecord(t *testing.T) {
	recs := []libdns.Record{
		libdns.RR{Name: "x", Type: "A", TTL: 300 * time.Second, Data: "198.51.100.7"},
		libdns.RR{Name: "x", Type: "A", TTL: time.Duration(math.MaxInt32+1) * time.Second, Data: "198.51.100.8"},
	}
	if _, err := Group(recs, "example.com", nil); err == nil {
		t.Fatal("Group accepted an out-of-range TTL on the second record of a set")
	}
}
