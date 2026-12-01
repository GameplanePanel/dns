// Package hub implements the cluster-side DNS hub of spec 046. It reconciles
// DNSRecordSet and DNSZone objects against the provider managers (managerapi)
// and never reads Secrets: the only Secret call it makes is the delete of a
// zone's Gameplane-created credentials once that zone is removed.
package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// DeleteCredentialsAnnotation marks a DNSZone whose credentials Secret was
// created by Gameplane for that zone alone. When such a zone is removed, the
// hub deletes the Secret after the zone's records are withdrawn, so a later
// reconnect under the same name starts clean. Zones without it (for example
// GitOps zones that reference an existing Secret) never lose their Secret.
const DeleteCredentialsAnnotation = "gameplane.local/dns-delete-credentials"

// zoneManagerKey is the manager key of the zone manager (hosted zones).
const zoneManagerKey = "zone"

const (
	maxJournal          = 20
	backoffBase         = 5 * time.Second
	backoffCap          = 5 * time.Minute
	notPublishedRequeue = time.Minute
	healthGrace         = 2 * time.Minute
	healthInterval      = 30 * time.Second
)

// Options configures a Hub.
type Options struct {
	// Client reads and writes the DNS custom resources. It must not be able to
	// read Secrets; it may delete them in CredentialsNamespace.
	Client client.Client
	// Namespace is the release namespace where Admin record sets live.
	Namespace string
	// CredentialsNamespace holds the provider credentials Secrets. Empty turns
	// off credentials cleanup on zone removal.
	CredentialsNamespace string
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
	credNS    string
	cluster   string
	managers  map[string]managerapi.Manager
	now       func() time.Time

	// kick requeues record sets from outside a reconcile (see requeue).
	kick chan event.GenericEvent

	mu        sync.Mutex
	zoneLocks map[string]*sync.Mutex
	gates     map[string]*gate
	hosted    map[string]hostedMemo
	checked   map[string]checkKey
	health    map[string]*managerHealth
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
		c:         o.Client,
		namespace: o.Namespace,
		credNS:    o.CredentialsNamespace,
		cluster:   o.ClusterID,
		managers:  managers,
		now:       now,
		kick:      make(chan event.GenericEvent, 256),
		zoneLocks: map[string]*sync.Mutex{},
		gates:     map[string]*gate{},
		hosted:    map[string]hostedMemo{},
		checked:   map[string]checkKey{},
		health:    map[string]*managerHealth{},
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

// normalizeName lowercases a DNS name and drops a trailing dot.
func normalizeName(n string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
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
