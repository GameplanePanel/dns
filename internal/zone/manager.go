package zone

import (
	"context"
	"fmt"
	"log/slog"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Provider is the Health name of the zone manager.
const Provider = managerapi.ProviderZone

// Manager implements managerapi.Manager for hosted zones. Record calls are not
// served: a hosted zone is replaced whole through PutHosted.
type Manager struct {
	zones   client.Reader
	store   *Store
	notify  *Notifier
	version string
	log     *slog.Logger
}

// NewManager returns the zone manager. Its content comes only from PutHosted.
func NewManager(zones client.Reader, store *Store, notify *Notifier, version string, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{zones: zones, store: store, notify: notify, version: version, log: log}
}

var _ managerapi.Manager = (*Manager)(nil)

// Health implements managerapi.Manager.
func (m *Manager) Health(context.Context) (managerapi.HealthResponse, error) {
	return managerapi.HealthResponse{Provider: Provider, Version: m.version, Instance: managerapi.ProcessInstance()}, nil
}

// CheckZone implements managerapi.Manager. The zone must be defined as a
// hosted zone in this cluster and its SOA data must be valid.
func (m *Manager) CheckZone(ctx context.Context, zone string) (managerapi.CheckResponse, error) {
	dz, err := findHostedZone(ctx, m.zones, zone)
	if err != nil {
		return managerapi.CheckResponse{}, fmt.Errorf("look up DNSZone %s: %w", zone, err)
	}
	if dz == nil || dz.Spec.Hosted == nil {
		return managerapi.CheckResponse{}, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "hosted zone is not defined in this cluster"}
	}
	soa := soaFromSpec(dz.Spec.Hosted.SOA)
	if err := ValidateSOA(soa); err != nil {
		return managerapi.CheckResponse{}, &managerapi.Error{Code: managerapi.CodeProviderError, Message: err.Error()}
	}
	return managerapi.CheckResponse{OK: true}, nil
}

// Records implements managerapi.Manager; hosted zones have no record calls.
func (m *Manager) Records(context.Context, string, string, string) (managerapi.RecordsResponse, error) {
	return managerapi.RecordsResponse{}, errNotHosted
}

// Owned implements managerapi.Manager; hosted zones have no record calls.
func (m *Manager) Owned(context.Context, string, string) (managerapi.OwnedResponse, error) {
	return managerapi.OwnedResponse{}, errNotHosted
}

// PutRecord implements managerapi.Manager; hosted zones have no record calls.
func (m *Manager) PutRecord(context.Context, string, managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	return managerapi.PutRecordResponse{}, errNotHosted
}

// DeleteRecord implements managerapi.Manager; hosted zones have no record calls.
func (m *Manager) DeleteRecord(context.Context, string, managerapi.DeleteRecordRequest) error {
	return errNotHosted
}

// PutHosted implements managerapi.Manager. The content is validated, swapped in
// and, when the serial increased, announced to the allowed secondaries.
func (m *Manager) PutHosted(ctx context.Context, zone string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	changed, err := m.store.Put(zone, content)
	if err != nil {
		return managerapi.HostedResponse{}, err
	}
	if changed {
		m.log.Info("hosted zone updated", "zone", dnsname.Canonical(zone), "serial", content.Serial, "records", len(content.Records))
		m.notify.Notify(ctx, dnsname.Canonical(zone), content.Serial)
	}
	return managerapi.HostedResponse{Serial: content.Serial}, nil
}

// soaFromSpec converts the CRD SOA data to the wire form, clamping negatives to 0.
func soaFromSpec(s crd.SOASpec) managerapi.SOA {
	u := func(v int32) uint32 {
		if v < 0 {
			return 0
		}
		return uint32(v)
	}
	return managerapi.SOA{
		MName:   s.MName,
		RName:   s.RName,
		Refresh: u(s.Refresh),
		Retry:   u(s.Retry),
		Expire:  u(s.Expire),
		Minimum: u(s.Minimum),
	}
}
