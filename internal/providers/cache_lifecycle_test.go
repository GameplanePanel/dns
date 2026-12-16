package providers

import (
	"testing"
	"time"
)

// A zone deleted and created again with the same spec is a new object: its
// cached provider is not reused.
func TestCacheDoesNotReuseProviderOfARecreatedZone(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	old := openKey{uid: "uid-old", generation: 1, secretRef: "creds"}
	c.store("example.com", old, newMem())

	recreated := old
	recreated.uid = "uid-new"
	if _, ok := c.provider("example.com", recreated); ok {
		t.Fatal("provider of the deleted zone reused for the recreated zone")
	}
}

// Storing a provider removes the entries of other zones past ProviderTTL, so a
// zone that is no longer used does not keep its provider and records.
func TestCacheStoreSweepsExpiredEntries(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	key := openKey{generation: 1, secretRef: "creds"}
	c.store("gone.example.com", key, newMem())
	clock = clock.Add(30 * time.Second)
	c.store("young.example.com", key, newMem())

	clock = clock.Add(30 * time.Second) // gone is a minute old, young half that
	c.store("example.com", key, newMem())
	if _, ok := c.entries["gone.example.com"]; ok {
		t.Fatal("expired entry of an unused zone was kept")
	}
	if _, ok := c.entries["young.example.com"]; !ok {
		t.Fatal("entry still within ProviderTTL was removed")
	}
	if len(c.entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(c.entries))
	}
}

// Evictions keep no state per zone, so zone churn does not grow the cache.
func TestCacheEvictionsKeepNoStatePerZone(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	for _, zone := range []string{"a.example.com", "b.example.com", "c.example.com"} {
		c.store(zone, openKey{evictions: c.epoch(zone)}, newMem())
		c.evict(zone)
	}
	if len(c.entries) != 0 {
		t.Fatalf("entries after evicting every zone = %d, want 0", len(c.entries))
	}
	if c.evictions != 3 {
		t.Fatalf("eviction count = %d, want 3", c.evictions)
	}
}

// An eviction of one zone leaves the providers of the other zones cached.
func TestCacheEvictionOfOneZoneKeepsOthers(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	key := openKey{generation: 1, secretRef: "creds", evictions: c.epoch("b.example.com")}
	c.store("b.example.com", key, newMem())

	c.evict("a.example.com")
	key.evictions = c.epoch("b.example.com") // what the next Open of b looks up with
	if _, ok := c.provider("b.example.com", key); !ok {
		t.Fatal("eviction of another zone dropped this zone's provider")
	}
}
