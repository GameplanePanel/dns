package providers

import (
	"testing"
	"time"
)

// A provider built from credentials that were rejected (and evicted) while it
// was being built serves its own call but is not cached, so the next call
// reads the Secret again.
func TestCacheDoesNotStoreProviderBuiltBeforeAnEviction(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	key := openKey{generation: 1, secretRef: "creds", evictions: c.epoch("example.com")}

	c.store("example.com", key, newMem()) // open A stores its provider
	c.evict("example.com")                // A's provider is rejected

	// Open B began before the eviction, with the same key.
	p := newMem()
	if got := c.store("example.com", key, p); got != Provider(p) {
		t.Fatalf("store returned %T, want the uncached provider", got)
	}
	if _, ok := c.provider("example.com", key); ok {
		t.Fatal("a provider built before the eviction was cached")
	}

	// An open that begins after the eviction is cached again.
	key.evictions = c.epoch("example.com")
	if _, ok := c.store("example.com", key, newMem()).(*cachedProvider); !ok {
		t.Fatal("store did not cache a provider built after the last eviction")
	}
	if _, ok := c.provider("example.com", key); !ok {
		t.Fatal("provider not cached")
	}
}
