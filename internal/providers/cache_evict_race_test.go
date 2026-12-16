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
	key := openKey{generation: 1, secretRef: "creds"}

	epoch := c.epoch("example.com")       // open B misses and starts building
	c.store("example.com", key, newMem()) // open A stores its provider
	c.evict("example.com")                // A's provider is rejected

	p := newMem()
	if got := c.storeIf("example.com", key, p, epoch); got != Provider(p) {
		t.Fatalf("storeIf returned %T, want the uncached provider", got)
	}
	if _, ok := c.provider("example.com", key); ok {
		t.Fatal("a provider built before the eviction was cached")
	}

	// Without an eviction in between, the provider is cached.
	epoch = c.epoch("example.com")
	if _, ok := c.storeIf("example.com", key, newMem(), epoch).(*cachedProvider); !ok {
		t.Fatal("storeIf did not cache a provider built after the last eviction")
	}
	if _, ok := c.provider("example.com", key); !ok {
		t.Fatal("provider not cached")
	}
}
