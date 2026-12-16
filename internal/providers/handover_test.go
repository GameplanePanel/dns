package providers

import (
	"context"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// After a hand-over within the cluster, the A and the AAAA record of one name
// can belong to different servers. Each marker value stands on its own: both
// servers keep writing and deleting their own record, and the cluster owns both.
func TestHandOverLeavesTypesOfOneNameWithDifferentServers(t *testing.T) {
	ctx := context.Background()
	p := newMem()
	m := testManager(p, nil)
	mkA := marker("cluster-a", "mc", "A")
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", mkA); err != nil {
		t.Fatal(err)
	}
	if err := put(t, m, "play.example.com", "AAAA", "2001:db8::7", marker("cluster-a", "mc", "AAAA")); err != nil {
		t.Fatal(err)
	}
	// The AAAA record moves to another server of the same cluster.
	mkAAAA := marker("cluster-a", "other", "AAAA")
	if err := put(t, m, "play.example.com", "AAAA", "2001:db8::8", mkAAAA); err != nil {
		t.Fatalf("hand-over of AAAA: %v", err)
	}

	owned, err := m.Owned(ctx, "example.com", "cluster-a")
	if err != nil || len(owned.Records) != 2 {
		t.Fatalf("Owned = %+v, %v; want both records", owned, err)
	}
	got := map[string]bool{}
	for _, mk := range owned.Markers {
		got[mk] = true
	}
	if !got[mkA] || !got[mkAAAA] {
		t.Fatalf("Owned markers = %v, want %q and %q", owned.Markers, mkA, mkAAAA)
	}

	// The first server still updates its A record next to the moved AAAA.
	if err := put(t, m, "play.example.com", "A", "198.51.100.9", mkA); err != nil {
		t.Fatalf("A update beside a handed-over AAAA: %v", err)
	}
	// The new owner deletes its AAAA record; the A record and its marker stay.
	if err := m.DeleteRecord(ctx, "example.com", managerapi.DeleteRecordRequest{
		Name: "play.example.com", Type: "AAAA", Marker: mkAAAA,
	}); err != nil {
		t.Fatalf("DeleteRecord AAAA: %v", err)
	}
	owned, err = m.Owned(ctx, "example.com", "cluster-a")
	if err != nil || len(owned.Records) != 1 || owned.Records[0].Type != "A" || owned.Markers[0] != mkA {
		t.Fatalf("after deleting AAAA Owned = %+v, %v; want only the A record", owned, err)
	}
}
