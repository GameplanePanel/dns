// Package rrset turns the per-record lists of the libdns providers (Cloudflare,
// OVH, RFC 2136) into the one-set-per-name-and-type form of the manager
// protocol.
package rrset

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/libdns/libdns"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Group returns one record set per name and type, in the order each set first
// appears in recs. Names become canonical FQDNs inside origin and types upper
// case. The TTL of a set is the TTL of its first record; every record's TTL is
// checked, so one out of range fails the call. value, when not nil, rewrites
// each record's data (for example to drop a provider's trailing dot).
func Group(recs []libdns.Record, origin string, value func(typ, data string) string) ([]managerapi.Record, error) {
	type setID struct{ name, typ string }
	var order []setID
	sets := map[setID]*managerapi.Record{}
	for _, rec := range recs {
		rr := rec.RR()
		id := setID{name: dnsname.Canonical(libdns.AbsoluteName(rr.Name, origin)), typ: strings.ToUpper(rr.Type)}
		ttl, err := TTLSeconds(rr.TTL)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", id.name, id.typ, err)
		}
		set, ok := sets[id]
		if !ok {
			set = &managerapi.Record{Name: id.name, Type: id.typ, TTL: ttl}
			sets[id] = set
			order = append(order, id)
		}
		data := rr.Data
		if value != nil {
			data = value(id.typ, data)
		}
		set.Values = append(set.Values, data)
	}
	out := make([]managerapi.Record, 0, len(order))
	for _, id := range order {
		out = append(out, *sets[id])
	}
	return out, nil
}

// TTLSeconds converts a libdns TTL to whole seconds for the wire type, refusing
// values that do not fit in an int32 (gosec G115).
func TTLSeconds(d time.Duration) (int, error) {
	secs := int64(d / time.Second)
	if secs < 0 || secs > math.MaxInt32 {
		return 0, fmt.Errorf("record TTL %d seconds is out of range", secs)
	}
	return int(secs), nil
}
