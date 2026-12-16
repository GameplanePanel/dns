package providers

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Cache keeps what Zones.Open builds, so that the calls the hub makes for one
// record do not each re-read the credentials Secret and download the whole
// zone from the provider.
//
//   - The provider of a zone is reused for ProviderTTL, as long as the
//     DNSZone object (its UID: a zone deleted and created again is a new
//     object), its spec generation, credentials Secret name and test
//     annotation are unchanged. A zone test (a changed crd.TestAnnotation) and any
//     credentials_rejected answer therefore always load the Secret again; a
//     Secret edited in place is picked up within ProviderTTL.
//   - The records the provider returns are reused for ReadTTL by the read
//     calls (Records, Owned). Every write drops them, and the adapter reads
//     fresh records before every write it checks ownership for (PutRecord,
//     DeleteRecord), so cached records never decide what is written. Answers
//     to the hub's read calls may be up to ReadTTL old.
//   - Entries past ProviderTTL are removed whenever a provider is stored, so
//     zones that are no longer used do not keep theirs.
type Cache struct {
	ProviderTTL time.Duration
	ReadTTL     time.Duration
	// Now returns the current time; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	entries map[string]*cacheEntry
	// evictions counts the evictions of every zone, so that a provider built
	// before an eviction is not cached after it (see epoch and store). One
	// counter for the whole cache keeps no state per zone; an eviction only
	// leaves the opens in flight at that moment uncached, which costs each of
	// them one more Secret read on its next call.
	evictions uint64
}

// cacheEntry is the cached provider of one zone and its last record list.
type cacheEntry struct {
	key     openKey
	opened  time.Time
	p       *cachedProvider
	records []managerapi.Record
	readAt  time.Time
	// gen counts the writes; a read that started before a write is not kept.
	gen uint64
}

// openKey is what a cached provider was built from.
type openKey struct {
	uid        types.UID
	generation int64
	secretRef  string
	test       string
	// evictions is the cache's eviction count when the open began.
	evictions uint64
}

func (c *Cache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// provider returns the cached provider of zone when it was built from key and
// is younger than ProviderTTL. The eviction count is not compared: it only
// guards store (see Cache.evictions), and an eviction of another zone must not
// drop this one's provider; an eviction of zone itself already removed it.
func (c *Cache) provider(zone string, key openKey) (Provider, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[zone]
	if !ok {
		return nil, false
	}
	key.evictions = e.key.evictions
	if e.key != key || c.now().Sub(e.opened) >= c.ProviderTTL {
		// Out of date: drop it so the old provider and records are freed.
		delete(c.entries, zone)
		return nil, false
	}
	return e.p, true
}

// store caches p as the provider of zone, built from key, and returns the
// caching wrapper to use.
//
// When a zone was evicted since key.evictions was read, p may have been built
// from credentials that were rejected meanwhile: it is returned uncached, so
// it serves only the call that built it and the next call reads the Secret
// again.
func (c *Cache) store(zone string, key openKey, p Provider) Provider {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evictions != key.evictions {
		return p
	}
	if c.entries == nil {
		c.entries = map[string]*cacheEntry{}
	}
	c.sweep()
	cp := &cachedProvider{Provider: p, cache: c, zone: zone}
	c.entries[zone] = &cacheEntry{key: key, opened: c.now(), p: cp}
	return cp
}

// evict drops everything cached for zone.
func (c *Cache) evict(zone string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, zone)
	c.evictions++
}

// epoch returns the eviction count to put in openKey.evictions for an open
// of zone. The count is shared by all zones (see Cache.evictions).
func (c *Cache) epoch(_ string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evictions
}

// sweep removes the entries past ProviderTTL. c.mu must be held.
func (c *Cache) sweep() {
	now := c.now()
	for zone, e := range c.entries {
		if now.Sub(e.opened) >= c.ProviderTTL {
			delete(c.entries, zone)
		}
	}
}

// cachedRecords returns the records of zone read less than ReadTTL ago by
// provider cp, and the write generation to pass to keepRecords.
func (c *Cache) cachedRecords(zone string, cp *cachedProvider) ([]managerapi.Record, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[zone]
	if !ok || e.p != cp {
		return nil, 0, false
	}
	if e.records != nil {
		if c.now().Sub(e.readAt) < c.ReadTTL {
			return e.records, e.gen, true
		}
		e.records = nil
	}
	return nil, e.gen, false
}

// keepRecords caches records read by cp, unless a write happened since the
// read began (gen moved on) or cp is no longer the zone's provider.
func (c *Cache) keepRecords(zone string, cp *cachedProvider, gen uint64, records []managerapi.Record) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[zone]
	if !ok || e.p != cp || e.gen != gen {
		return
	}
	e.records = records
	e.readAt = c.now()
}

// dropRecords forgets the records of zone after a write. A write through a
// provider that is no longer cached still changes the zone, so it drops the
// records of whichever entry the zone has now.
func (c *Cache) dropRecords(zone string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[zone]; ok {
		e.records = nil
		e.gen++
	}
}

// cachedProvider is a Provider whose record list is cached for reads. It
// drops the zone's cache entry when the provider rejects the credentials.
type cachedProvider struct {
	Provider
	cache *Cache
	zone  string
}

// freshReader is a Provider that can skip its read cache. The adapter reads
// fresh records before every write it checks ownership for.
type freshReader interface {
	GetRecordsFresh(ctx context.Context) ([]managerapi.Record, error)
}

// GetRecords implements Provider from the cache when it is recent enough.
func (p *cachedProvider) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	if recs, _, ok := p.cache.cachedRecords(p.zone, p); ok {
		return cloneRecords(recs), nil
	}
	return p.GetRecordsFresh(ctx)
}

// GetRecordsFresh reads the records from the provider and caches them.
func (p *cachedProvider) GetRecordsFresh(ctx context.Context) ([]managerapi.Record, error) {
	_, gen, _ := p.cache.cachedRecords(p.zone, p)
	recs, err := p.Provider.GetRecords(ctx)
	if err != nil {
		p.check(err)
		return nil, err
	}
	p.cache.keepRecords(p.zone, p, gen, cloneRecords(recs))
	return recs, nil
}

// PutRecords implements Provider and drops the cached records.
func (p *cachedProvider) PutRecords(ctx context.Context, records []managerapi.Record) error {
	defer p.cache.dropRecords(p.zone)
	err := p.Provider.PutRecords(ctx, records)
	p.check(err)
	return err
}

// DeleteRecords implements Provider and drops the cached records.
func (p *cachedProvider) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	defer p.cache.dropRecords(p.zone)
	err := p.Provider.DeleteRecords(ctx, records)
	p.check(err)
	return err
}

// check evicts the zone when the provider rejected its credentials, so the
// next call reads the Secret again.
func (p *cachedProvider) check(err error) {
	var me *managerapi.Error
	if errors.As(err, &me) && me.Code == managerapi.CodeCredentialsRejected {
		p.cache.evict(p.zone)
	}
}

// cloneRecords copies records so callers cannot change the cached list.
func cloneRecords(recs []managerapi.Record) []managerapi.Record {
	out := make([]managerapi.Record, len(recs))
	for i, r := range recs {
		r.Values = append([]string(nil), r.Values...)
		out[i] = r
	}
	return out
}

// openKeyOf returns what a provider for dz is built from.
func openKeyOf(dz *crd.DNSZone) openKey {
	return openKey{
		uid:        dz.UID,
		generation: dz.Generation,
		secretRef:  dz.Spec.CredentialsSecretRef,
		test:       dz.Annotations[crd.TestAnnotation],
	}
}
