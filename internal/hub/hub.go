// Package hub implements the cluster-side DNS hub of spec 046. It reconciles
// DNSRecordSet and DNSZone objects against the provider managers (managerapi)
// and never reads, writes or deletes Secrets: a removed zone's Gameplane-created
// credentials Secret is deleted by the zone's provider manager on the hub's
// request (FR-012).
package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

// ZoneFinalizer is set on every DNSZone so that its owned records are withdrawn
// before the zone object disappears (unless the zone is paused).
const ZoneFinalizer = "gameplane.local/dns-zone"

// zoneManagerKey is the manager key of the zone manager (hosted zones).
const zoneManagerKey = managerapi.ProviderZone

const (
	maxJournal  = 20
	backoffBase = 5 * time.Second
	backoffCap  = 5 * time.Minute
	// gateForget is how long after a backoff window a failure counts as a new
	// outage. It is longer than any retry, so an ongoing outage never resets.
	gateForget          = time.Hour
	notPublishedRequeue = time.Minute
	healthGrace         = 2 * time.Minute
	healthInterval      = 30 * time.Second
	// healthCallTimeout bounds one health call, well inside healthInterval.
	healthCallTimeout = 10 * time.Second
)

// Options configures a Hub.
type Options struct {
	// Client reads and writes the DNS custom resources. It must not be able to
	// read, write or delete Secrets.
	Client client.Client
	// Namespace is the release namespace where Admin record sets live.
	Namespace string
	// ClusterID is written into every ownership marker.
	ClusterID string
	// Managers maps a provider key (cloudflare, ovh, hetzner, rfc2136, zone)
	// to its manager client.
	Managers map[string]managerapi.Manager
	// Now returns the current time; nil means time.Now. Tests inject a clock.
	Now func() time.Time
}

// Hub holds the state shared by the record set, zone and health reconcilers.
type Hub struct {
	c         client.Client
	namespace string
	cluster   string
	managers  map[string]managerapi.Manager
	now       func() time.Time

	// kick requeues record sets from outside a reconcile (see requeue).
	kick chan event.GenericEvent

	mu        sync.Mutex
	zoneLocks map[string]*sync.Mutex
	// gates holds the backoff state per zone, and per countGate(zone).
	gates map[string]*gate
	// recordGates holds the backoff state per record the provider refused.
	recordGates map[recordKey]*recordGate
	hosted      map[string]hostedMemo
	// unconfirmed holds, per hosted zone, the last content sent whose answer
	// was lost (see numberHosted).
	unconfirmed map[string]hostedMemo
	checked     map[string]checkKey
	health      map[string]*managerHealth
	// changed holds the provider zones a record was written to or deleted
	// from since their status was last refreshed (see refreshChangedZones).
	changed map[string]bool
}

// New returns a Hub. ClusterID and Client are required.
func New(o Options) (*Hub, error) {
	if o.Client == nil {
		return nil, errors.New("hub: client is required")
	}
	if o.ClusterID == "" {
		return nil, errors.New("hub: cluster id is required")
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	managers := make(map[string]managerapi.Manager, len(o.Managers))
	for k, v := range o.Managers {
		managers[k] = v
	}
	return &Hub{
		c:           o.Client,
		namespace:   o.Namespace,
		cluster:     o.ClusterID,
		managers:    managers,
		now:         now,
		kick:        make(chan event.GenericEvent, 256),
		zoneLocks:   map[string]*sync.Mutex{},
		gates:       map[string]*gate{},
		recordGates: map[recordKey]*recordGate{},
		hosted:      map[string]hostedMemo{},
		unconfirmed: map[string]hostedMemo{},
		checked:     map[string]checkKey{},
		health:      map[string]*managerHealth{},
		changed:     map[string]bool{},
	}, nil
}

// managerKey returns the manager that serves zone.
func managerKey(z *crd.DNSZone) string {
	if z.Spec.Kind == crd.ZoneKindHosted {
		return zoneManagerKey
	}
	return z.Spec.Provider
}

// managerFor returns the manager that serves zone, or an error when none is
// configured.
func (h *Hub) managerFor(z *crd.DNSZone) (managerapi.Manager, error) {
	key := managerKey(z)
	m, ok := h.managers[key]
	if !ok {
		return nil, fmt.Errorf("no manager configured for %q", key)
	}
	return m, nil
}

// isUnreachable reports whether err is a transport failure rather than an
// answer from a manager.
func isUnreachable(err error) bool {
	var me *managerapi.Error
	return !errors.As(err, &me)
}

// managerCode returns the protocol code of err, or "" for transport failures.
func managerCode(err error) string {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me.Code
	}
	return ""
}

// ownerRef identifies the owner of a record set: a GameServer or the admin.
type ownerRef struct {
	Namespace string
	Name      string
}

func refOf(rs *crd.DNSRecordSet) ownerRef {
	return ownerRef{Namespace: rs.Namespace, Name: rs.Spec.Owner.Name}
}

// marker returns the serialized ownership marker of ref for one record type.
func (h *Hub) marker(ref ownerRef, recordType string) string {
	return owner.Marker{Cluster: h.cluster, Namespace: ref.Namespace, Name: ref.Name, Type: recordType}.String()
}

// isSelf reports whether a parsed marker names ref in this cluster.
func (h *Hub) isSelf(mk owner.Marker, ref ownerRef) bool {
	return mk.Cluster == h.cluster && mk.Namespace == ref.Namespace && mk.Name == ref.Name
}

// ownerLabel names the server a marker belongs to, for status reasons.
func (h *Hub) ownerLabel(mk owner.Marker) string {
	if mk.Cluster == h.cluster {
		return mk.Name
	}
	return mk.Name + " in cluster " + mk.Cluster
}

// listZones returns every DNSZone.
func (h *Hub) listZones(ctx context.Context) ([]crd.DNSZone, error) {
	var l crd.DNSZoneList
	if err := h.c.List(ctx, &l); err != nil {
		return nil, fmt.Errorf("list dns zones: %w", err)
	}
	return l.Items, nil
}

// listSets returns every DNSRecordSet in every namespace.
func (h *Hub) listSets(ctx context.Context) ([]crd.DNSRecordSet, error) {
	var l crd.DNSRecordSetList
	if err := h.c.List(ctx, &l); err != nil {
		return nil, fmt.Errorf("list dns record sets: %w", err)
	}
	return l.Items, nil
}

// requeue asks the record set controller to reconcile one set again. It never
// blocks; a full buffer drops the request, and the set is picked up on its
// next periodic requeue.
func (h *Hub) requeue(namespace, name string) {
	obj := &crd.DNSRecordSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	select {
	case h.kick <- event.GenericEvent{Object: obj}:
	default:
	}
}
