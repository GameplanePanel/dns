package providers

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// countingProvider is a memProvider that counts its calls.
type countingProvider struct {
	*memProvider
	mu     sync.Mutex
	reads  int
	writes int
}

func (p *countingProvider) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	p.mu.Lock()
	p.reads++
	p.mu.Unlock()
	return p.memProvider.GetRecords(ctx)
}

func (p *countingProvider) PutRecords(ctx context.Context, recs []managerapi.Record) error {
	p.mu.Lock()
	p.writes++
	p.mu.Unlock()
	return p.memProvider.PutRecords(ctx, recs)
}

func (p *countingProvider) DeleteRecords(ctx context.Context, recs []managerapi.Record) error {
	p.mu.Lock()
	p.writes++
	p.mu.Unlock()
	return p.memProvider.DeleteRecords(ctx, recs)
}

func (p *countingProvider) count() (reads, writes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads, p.writes
}

type cacheFixture struct {
	clock  time.Time
	c      client.Client
	zones  *Zones
	m      managerapi.Manager
	p      *countingProvider
	builds int
}

func newCacheFixture(t *testing.T) *cacheFixture {
	t.Helper()
	f := &cacheFixture{clock: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f.p = &countingProvider{memProvider: newMem()}
	f.c = zonesFixture(t, nil,
		providerZone("example-com", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
		credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}))
	f.zones = zonesFor(f.c, func(string, map[string][]byte) (Provider, error) {
		f.builds++
		return f.p, nil
	})
	f.zones.Cache = &Cache{ProviderTTL: time.Minute, ReadTTL: 5 * time.Second, Now: func() time.Time { return f.clock }}
	f.m = ManagerFor("rfc2136", "test", f.zones.Open, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

func (f *cacheFixture) records(t *testing.T, name, typ string) managerapi.RecordsResponse {
	t.Helper()
	resp, err := f.m.Records(t.Context(), "example.com", name, typ)
	if err != nil {
		t.Fatalf("Records(%s %s): %v", name, typ, err)
	}
	return resp
}

// The reads of one hub reconcile (the record, then its marker) cost one zone
// download and one Secret read, not one each.
func TestCacheServesReadsOfOneReconcileFromOneDownload(t *testing.T) {
	f := newCacheFixture(t)
	f.records(t, "play.example.com", "A")
	f.records(t, "_gameplane-owner.play.example.com", "TXT")
	if _, err := f.m.Owned(t.Context(), "example.com", "c1"); err != nil {
		t.Fatalf("Owned: %v", err)
	}
	if reads, _ := f.p.count(); reads != 1 {
		t.Fatalf("zone downloads = %d, want 1", reads)
	}
	if f.builds != 1 {
		t.Fatalf("providers built = %d, want 1", f.builds)
	}

	// After ReadTTL the zone is downloaded again, with the same provider.
	f.clock = f.clock.Add(5 * time.Second)
	f.records(t, "play.example.com", "A")
	if reads, _ := f.p.count(); reads != 2 {
		t.Fatalf("zone downloads after the read TTL = %d, want 2", reads)
	}
	if f.builds != 1 {
		t.Fatalf("providers built within the provider TTL = %d, want 1", f.builds)
	}

	// After ProviderTTL the Secret is read and the provider built again.
	f.clock = f.clock.Add(time.Minute)
	f.records(t, "play.example.com", "A")
	if f.builds != 2 {
		t.Fatalf("providers built after the provider TTL = %d, want 2", f.builds)
	}
}

// A write reads fresh records for its ownership check, and drops the cached
// list, so the next read sees the write.
func TestCacheNeverDecidesAWriteOnCachedRecords(t *testing.T) {
	f := newCacheFixture(t)
	f.records(t, "play.example.com", "A")

	// Someone else creates the record behind the cache's back.
	f.p.sets[f.p.key("play.example.com", "A")] = managerapi.Record{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"192.0.2.1"}}
	if got := f.records(t, "play.example.com", "A"); len(got.Records) != 0 {
		t.Fatalf("cached read = %+v, want the cached empty answer", got.Records)
	}

	_, err := f.m.PutRecord(t.Context(), "example.com", managerapi.PutRecordRequest{
		Record: managerapi.Record{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}},
		Marker: marker("c1", "mc", "A"),
	})
	assertCode(t, err, managerapi.CodeNotOwned)
	if got := f.p.sets[f.p.key("play.example.com", "A")].Values; len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("unowned record changed to %v", got)
	}

	// A successful write drops the cache: the next read shows it.
	delete(f.p.sets, f.p.key("play.example.com", "A"))
	if _, err := f.m.PutRecord(t.Context(), "example.com", managerapi.PutRecordRequest{
		Record: managerapi.Record{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}},
		Marker: marker("c1", "mc", "A"),
	}); err != nil {
		t.Fatalf("PutRecord: %v", err)
	}
	if got := f.records(t, "play.example.com", "A"); len(got.Records) != 1 || got.Records[0].Values[0] != "198.51.100.7" {
		t.Fatalf("read after the write = %+v, want the written record", got.Records)
	}
}

// A changed test annotation (a zone test) or spec loads the credentials again
// at once.
func TestCacheReopensOnZoneTestAndSpecChange(t *testing.T) {
	f := newCacheFixture(t)
	f.records(t, "play.example.com", "A")

	var z crd.DNSZone
	if err := f.c.Get(t.Context(), client.ObjectKey{Name: "example-com"}, &z); err != nil {
		t.Fatalf("get zone: %v", err)
	}
	z.Annotations = map[string]string{crd.TestAnnotation: "2026-12-16T00:00:00Z"}
	if err := f.c.Update(t.Context(), &z); err != nil {
		t.Fatalf("update zone: %v", err)
	}
	f.records(t, "play.example.com", "A")
	if f.builds != 2 {
		t.Fatalf("providers built after a zone test = %d, want 2", f.builds)
	}
}

// A credentials_rejected answer drops the cached provider, so the next call
// reads the Secret again.
func TestCacheEvictsOnRejectedCredentials(t *testing.T) {
	f := newCacheFixture(t)
	f.records(t, "play.example.com", "A")
	f.clock = f.clock.Add(5 * time.Second) // past the read TTL, within the provider TTL

	f.p.err = &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "token revoked"}
	_, err := f.m.Records(t.Context(), "example.com", "play.example.com", "A")
	assertCode(t, err, managerapi.CodeCredentialsRejected)

	f.p.err = nil
	f.records(t, "play.example.com", "A")
	if f.builds != 2 {
		t.Fatalf("providers built after rejected credentials = %d, want 2", f.builds)
	}
}

func TestCloneRecordsIsIndependent(t *testing.T) {
	in := []managerapi.Record{{Name: "a", Type: "A", Values: []string{"1"}}}
	out := cloneRecords(in)
	out[0].Values[0] = "2"
	if in[0].Values[0] != "1" {
		t.Fatal("cloneRecords shares the values slice")
	}
}

func assertCode(t *testing.T, err error, want string) {
	t.Helper()
	if got := codeOf(t, err); got != want {
		t.Fatalf("error %v has code %q, want %q", err, got, want)
	}
}

func cacheAt(clock *time.Time) *Cache {
	return &Cache{ProviderTTL: time.Minute, ReadTTL: 5 * time.Second, Now: func() time.Time { return *clock }}
}

var someRecords = []managerapi.Record{{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"192.0.2.1"}}}

// A read that began before a write is not cached: it may miss the write.
func TestCacheDropsAReadThatRacedAWrite(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	cp := c.store("example.com", openKey{generation: 1}, newMem()).(*cachedProvider)

	_, gen, _ := c.cachedRecords("example.com", cp)
	c.dropRecords("example.com") // a write lands while the read is in flight
	c.keepRecords("example.com", cp, gen, someRecords)
	if _, _, ok := c.cachedRecords("example.com", cp); ok {
		t.Fatal("a read that started before a write was cached")
	}

	_, gen, _ = c.cachedRecords("example.com", cp)
	c.keepRecords("example.com", cp, gen, someRecords)
	if _, _, ok := c.cachedRecords("example.com", cp); !ok {
		t.Fatal("a read with no write in between was not cached")
	}
}

// A write through a provider that was replaced in the cache still drops the
// records cached by its successor: both write the same zone.
func TestCacheWriteThroughOldProviderDropsRecords(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	old := c.store("example.com", openKey{generation: 1}, newMem()).(*cachedProvider)
	cur := c.store("example.com", openKey{generation: 2}, newMem()).(*cachedProvider)
	_, gen, _ := c.cachedRecords("example.com", cur)
	c.keepRecords("example.com", cur, gen, someRecords)

	if err := old.PutRecords(t.Context(), someRecords); err != nil {
		t.Fatalf("PutRecords: %v", err)
	}
	if _, _, ok := c.cachedRecords("example.com", cur); ok {
		t.Fatal("records survived a write through the replaced provider")
	}
}

// An entry built from another key, or past ProviderTTL, is removed, not kept.
func TestCacheRemovesOutdatedEntries(t *testing.T) {
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := cacheAt(&clock)
	key := openKey{generation: 1, secretRef: "creds"}
	c.store("example.com", key, newMem())

	if _, ok := c.provider("example.com", openKey{generation: 1, secretRef: "other"}); ok {
		t.Fatal("provider reused after the Secret name changed")
	}
	if _, ok := c.entries["example.com"]; ok {
		t.Fatal("entry built from another Secret was kept")
	}

	c.store("example.com", key, newMem())
	clock = clock.Add(time.Minute)
	if _, ok := c.provider("example.com", key); ok {
		t.Fatal("provider reused past ProviderTTL")
	}
	if _, ok := c.entries["example.com"]; ok {
		t.Fatal("expired entry was kept")
	}
}

// Removing a zone's credentials forgets its cached provider.
func TestDeleteCredentialsEvictsCachedProvider(t *testing.T) {
	f := newCredFixture(t, removingZone(), labelledSecret())
	zones := f.zones()
	clock := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	zones.Cache = cacheAt(&clock)
	zones.Cache.store("example.com", openKey{}, newMem())

	if err := zones.DeleteCredentials(t.Context(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if _, ok := zones.Cache.entries["example.com"]; ok {
		t.Fatal("cached provider kept after its credentials were deleted")
	}
}
