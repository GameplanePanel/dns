package ovh

import (
	"reflect"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const (
	srvSub    = "_minecraft._tcp.mc"
	srvName   = srvSub + "." + testZone
	srvTarget = "0 0 31234 mc." + testZone + "."
)

// targets returns the stored SRV targets, as OVH holds them.
func (f *fakeOVH) targets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.recs {
		if r.FieldType == "SRV" {
			out = append(out, r.Target)
		}
	}
	return out
}

// OVH appends the zone to a target without a trailing dot, so the dot must
// reach OVH, whichever way the value was given.
func TestSRVTargetIsWrittenFullyQualified(t *testing.T) {
	for _, value := range []string{srvTarget, "0 0 31234 mc." + testZone} {
		f, c := newWriteClient(t)
		err := c.PutRecords(t.Context(), []managerapi.Record{{Name: srvName, Type: "SRV", TTL: 300, Values: []string{value}}})
		if err != nil {
			t.Fatalf("PutRecords(%q): %v", value, err)
		}
		if got := f.targets(); !reflect.DeepEqual(got, []string{srvTarget}) {
			t.Errorf("PutRecords(%q) stored %q, want %q", value, got, srvTarget)
		}
	}
}

// A record written without the dot is served with the zone twice. It must read
// back as different from the wanted value, and the next put must replace it.
func TestRelativeSRVTargetIsReplaced(t *testing.T) {
	f, c := newWriteClient(t)
	f.seed(wireRecord{FieldType: "SRV", SubDomain: srvSub, TTL: 300, Target: "0 0 31234 mc." + testZone})

	recs, err := c.GetRecords(t.Context())
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	served := "0 0 31234 mc." + testZone + "." + testZone + "."
	if len(recs) != 1 || !reflect.DeepEqual(recs[0].Values, []string{served}) {
		t.Fatalf("GetRecords = %+v, want one SRV set with %q", recs, served)
	}

	err = c.PutRecords(t.Context(), []managerapi.Record{{Name: srvName, Type: "SRV", TTL: 300, Values: []string{srvTarget}}})
	if err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if got := f.targets(); !reflect.DeepEqual(got, []string{srvTarget}) {
		t.Errorf("stored targets = %q, want only %q", got, srvTarget)
	}
}

// Writing the same SRV value again changes nothing at OVH.
func TestSRVPutTwiceWritesOnce(t *testing.T) {
	f, c := newWriteClient(t)
	rec := []managerapi.Record{{Name: srvName, Type: "SRV", TTL: 300, Values: []string{srvTarget}}}
	for range 2 {
		if err := c.PutRecords(t.Context(), rec); err != nil {
			t.Fatalf("PutRecords: %v", err)
		}
	}
	if got, want := f.written(), []string{"create SRV " + srvSub}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}
}
