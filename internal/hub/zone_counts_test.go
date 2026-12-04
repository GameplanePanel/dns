package hub

import (
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// A provider zone's ownedRecords and lastSyncTime follow record writes and
// deletes (FR-023); a reconcile that changes nothing leaves them alone, so the
// zone status patch cannot loop through the zone watch.
func TestProviderZoneCountsFollowRecordChanges(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{t: base}
	fm := newFakeManager()
	set := gameSet("mc",
		aRec("play.example.com", "203.0.113.7"),
		srvRec("_minecraft._tcp.play.example.com", "0 0 25565 play.example.com."),
	)
	h, c := newTestHub(t, clock, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), set)

	mustNoErr(t, reconcileErr(h, "games", "mc"), "publish")
	z := getZone(t, c, "example-com")
	if z.Status.OwnedRecords != 2 || z.Status.LastSyncTime == nil || !z.Status.LastSyncTime.Time.Equal(base) {
		t.Fatalf("after publish: ownedRecords=%d lastSyncTime=%v, want 2 at %s", z.Status.OwnedRecords, z.Status.LastSyncTime, base)
	}

	clock.t = base.Add(time.Minute)
	mustNoErr(t, reconcileErr(h, "games", "mc"), "unchanged")
	if z := getZone(t, c, "example-com"); !z.Status.LastSyncTime.Time.Equal(base) {
		t.Fatalf("lastSyncTime after a reconcile without change = %s, want %s", z.Status.LastSyncTime.Time, base)
	}

	clock.t = base.Add(2 * time.Minute)
	mustNoErr(t, c.Delete(ctx, getSet(t, c, "games", "mc")), "delete set")
	mustNoErr(t, reconcileErr(h, "games", "mc"), "withdraw")
	z = getZone(t, c, "example-com")
	if z.Status.OwnedRecords != 0 || !z.Status.LastSyncTime.Time.Equal(clock.t) {
		t.Fatalf("after withdraw: ownedRecords=%d lastSyncTime=%v, want 0 at %s", z.Status.OwnedRecords, z.Status.LastSyncTime, clock.t)
	}
}
