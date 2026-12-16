package zone

import (
	"slices"
	"sync"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Store holds the current content of every hosted zone. Content is swapped in
// whole under a lock, so a transfer always sees one consistent version. The
// store lives in memory only: after a restart it is empty until the hub sends
// the zone again (FR-018 is met by the hub, which keeps the serial and journal).
type Store struct {
	mu    sync.RWMutex
	zones map[string]managerapi.HostedZone
}

// NewStore returns an empty store.
func NewStore() *Store {
	return &Store{zones: map[string]managerapi.HostedZone{}}
}

// Put validates content and stores it for zone apex. It reports whether the
// serial increased, which is the condition for sending NOTIFY. A serial below
// the stored one is refused. The same serial with different records is refused,
// because secondaries would never see the change. The same serial with the same
// records is accepted without a change; this covers the hub resending content
// after a manager restart.
func (s *Store) Put(apex string, hz managerapi.HostedZone) (changed bool, err error) {
	if err := ValidateContent(apex, hz); err != nil {
		return false, err
	}
	key := dnsname.Canonical(apex)
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.zones[key]
	switch {
	case !ok:
		s.zones[key] = hz
		return true, nil
	case hz.Serial > cur.Serial:
		s.zones[key] = hz
		return true, nil
	case hz.Serial < cur.Serial:
		return false, invalid("serial %d is older than the stored serial %d", hz.Serial, cur.Serial)
	case !sameContent(cur, hz):
		return false, invalid("serial %d is already stored with different content", hz.Serial)
	default:
		s.zones[key] = hz
		return false, nil
	}
}

// Get returns the stored content of zone apex.
func (s *Store) Get(apex string) (managerapi.HostedZone, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hz, ok := s.zones[dnsname.Canonical(apex)]
	return hz, ok
}

// sameContent reports whether two contents hold the same SOA, nameservers and
// records. The journal is not part of the content.
func sameContent(a, b managerapi.HostedZone) bool {
	if a.SOA != b.SOA || !slices.Equal(a.NS, b.NS) || len(a.Records) != len(b.Records) {
		return false
	}
	for i := range a.Records {
		x, y := a.Records[i], b.Records[i]
		if x.Name != y.Name || x.Type != y.Type || x.TTL != y.TTL || !slices.Equal(x.Values, y.Values) {
			return false
		}
	}
	return true
}
