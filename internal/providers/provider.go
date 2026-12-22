// Package providers holds what every provider manager shares: the Provider
// interface a backend implements, the generic adapter that turns a Provider
// into a managerapi.Manager (ownership markers, idempotent puts, marker-checked
// deletes), and the zone lookup that loads each zone's credentials.
package providers

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

// ProviderLabel is the label a credentials Secret must carry, set to the
// provider type, before a manager reads it (FR-012, research R2).
const ProviderLabel = "gameplane.io/dns-credentials"

// checkRecordPrefix names the TXT record of the write test (CheckZone).
const checkRecordPrefix = "_gameplane-check."

// markerPrefix is the name prefix of every ownership marker TXT record.
var markerPrefix = owner.MarkerName("")

// Provider is one provider backend bound to one zone. It moves raw record sets
// and knows nothing about ownership; the adapter decides what may change.
type Provider interface {
	// Origin is the zone's FQDN without a trailing dot.
	Origin() string
	// GetRecords returns every record set of the zone, one Record per name and type.
	GetRecords(ctx context.Context) ([]managerapi.Record, error)
	// PutRecords replaces each named record set with the values it carries.
	PutRecords(ctx context.Context, records []managerapi.Record) error
	// DeleteRecords removes each named record set. A record without values
	// removes the whole set; a record with values removes only those values.
	DeleteRecords(ctx context.Context, records []managerapi.Record) error
}

// Factory opens the Provider of one DNSZone, named by its object name. It loads
// the zone's credentials itself and returns *managerapi.Error for the errors
// the protocol names (zone_not_found, credentials_rejected).
type Factory func(ctx context.Context, zone string) (Provider, error)

// ManagerFor returns the managerapi.Manager of a provider type. name is the
// provider type reported by Health, version the manager version, open the
// per-zone Factory and log the logger for unexpected provider failures.
func ManagerFor(name, version string, open Factory, log *slog.Logger) managerapi.Manager {
	if log == nil {
		log = slog.Default()
	}
	return &adapter{name: name, version: version, open: open, log: log}
}

type adapter struct {
	name    string
	version string
	open    Factory
	log     *slog.Logger
}

var _ managerapi.Manager = (*adapter)(nil)

// Health implements managerapi.Manager.
func (a *adapter) Health(context.Context) (managerapi.HealthResponse, error) {
	return managerapi.HealthResponse{Provider: a.name, Version: a.version, Instance: managerapi.ProcessInstance()}, nil
}

// CheckZone implements managerapi.Manager: it creates a probe TXT record and
// deletes it again, which proves both write and delete access, then reads the
// zone once. Every later call reads the zone, so credentials that may write but
// not read (a TSIG key without zone transfer) must not pass.
func (a *adapter) CheckZone(ctx context.Context, zone string) (managerapi.CheckResponse, error) {
	p, err := a.openZone(ctx, zone)
	if err != nil {
		return managerapi.CheckResponse{}, err
	}
	name := checkRecordPrefix + p.Origin()
	probe := managerapi.Record{
		Name:   name,
		Type:   "TXT",
		TTL:    60,
		Values: []string{"gameplane-check-" + strconv.FormatInt(time.Now().UnixNano(), 10)},
	}
	if err := p.PutRecords(ctx, []managerapi.Record{probe}); err != nil {
		return managerapi.CheckResponse{}, a.protocolError("write check record", err)
	}
	if err := p.DeleteRecords(ctx, []managerapi.Record{{Name: name, Type: "TXT"}}); err != nil {
		return managerapi.CheckResponse{}, a.protocolError("delete check record", err)
	}
	if _, err := freshRecords(ctx, p); err != nil {
		return managerapi.CheckResponse{}, a.protocolError("read records", err)
	}
	return managerapi.CheckResponse{OK: true}, nil
}

// Records implements managerapi.Manager. It returns the one record set that
// matches name and type, owned or not, or an empty list.
func (a *adapter) Records(ctx context.Context, zone, name, recordType string) (managerapi.RecordsResponse, error) {
	p, err := a.openZone(ctx, zone)
	if err != nil {
		return managerapi.RecordsResponse{}, err
	}
	all, err := p.GetRecords(ctx)
	if err != nil {
		return managerapi.RecordsResponse{}, a.protocolError("read records", err)
	}
	out := []managerapi.Record{}
	for _, r := range all {
		if setKey(r.Name, r.Type) == setKey(name, recordType) {
			out = append(out, r)
		}
	}
	return managerapi.RecordsResponse{Records: out}, nil
}

// Owned implements managerapi.Manager. A record is owned by cluster when a
// marker TXT record at its name holds a value that names cluster and the
// record's type; the marker value is returned next to each record.
func (a *adapter) Owned(ctx context.Context, zone, cluster string) (managerapi.OwnedResponse, error) {
	p, err := a.openZone(ctx, zone)
	if err != nil {
		return managerapi.OwnedResponse{}, err
	}
	all, err := p.GetRecords(ctx)
	if err != nil {
		return managerapi.OwnedResponse{}, a.protocolError("read records", err)
	}
	index := indexRecords(all)
	out := managerapi.OwnedResponse{Records: []managerapi.Record{}, Markers: []string{}}
	for _, marker := range all {
		if !strings.EqualFold(marker.Type, "TXT") || !strings.HasPrefix(dnsname.Canonical(marker.Name), markerPrefix) {
			continue
		}
		target := strings.TrimPrefix(dnsname.Canonical(marker.Name), markerPrefix)
		for _, v := range marker.Values {
			m, err := owner.Parse(v)
			if err != nil || m.Cluster != cluster {
				continue
			}
			set, ok := index[setKey(target, m.Type)]
			if !ok {
				continue
			}
			out.Records = append(out.Records, set)
			out.Markers = append(out.Markers, v)
		}
	}
	return out, nil
}

// PutRecord implements managerapi.Manager. It refuses to replace a record that
// another cluster owns, or an unowned record of the same name and type. A
// marker owned by the same cluster but another server is taken over: the hub
// decides hand-overs, the manager only checks the cluster. Other types' marker
// values are kept verbatim.
func (a *adapter) PutRecord(ctx context.Context, zone string, req managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	m, err := owner.Parse(req.Marker)
	if err != nil {
		return managerapi.PutRecordResponse{}, invalid("ownership marker is malformed")
	}
	name := dnsname.Canonical(req.Record.Name)
	if name == "" || len(req.Record.Values) == 0 || m.Type != strings.ToUpper(req.Record.Type) {
		return managerapi.PutRecordResponse{}, invalid("record and marker do not match")
	}
	recType := m.Type
	p, err := a.openZone(ctx, zone)
	if err != nil {
		return managerapi.PutRecordResponse{}, err
	}
	all, err := freshRecords(ctx, p)
	if err != nil {
		return managerapi.PutRecordResponse{}, a.protocolError("read records", err)
	}
	index := indexRecords(all)
	markerName := owner.MarkerName(name)
	marker := index[setKey(markerName, "TXT")]

	typeOwned := false
	for _, v := range marker.Values {
		cur, err := owner.Parse(v)
		if err != nil || cur.Type != recType {
			continue
		}
		if cur.Cluster != m.Cluster {
			return managerapi.PutRecordResponse{}, notOwned("record is owned by another cluster")
		}
		typeOwned = true
	}
	if _, exists := index[setKey(name, recType)]; exists && !typeOwned {
		return managerapi.PutRecordResponse{}, notOwned("record exists and is not owned by Gameplane")
	}

	merged := make([]string, 0, len(marker.Values)+1)
	for _, v := range marker.Values {
		if mt, parsed := parseType(v); parsed && mt == recType {
			continue
		}
		merged = append(merged, v)
	}
	merged = append(merged, req.Marker)

	applied := managerapi.Record{Name: name, Type: recType, TTL: req.Record.TTL, Values: req.Record.Values}
	markerRecord := managerapi.Record{Name: markerName, Type: "TXT", TTL: req.Record.TTL, Values: merged}
	if err := p.PutRecords(ctx, []managerapi.Record{applied, markerRecord}); err != nil {
		return managerapi.PutRecordResponse{}, a.protocolError("write record", err)
	}
	return managerapi.PutRecordResponse{Applied: applied}, nil
}

// DeleteRecord implements managerapi.Manager. The record goes only while the
// marker at the provider equals req.Marker; the marker value of this type is
// then removed, and the marker TXT record too when no value is left.
func (a *adapter) DeleteRecord(ctx context.Context, zone string, req managerapi.DeleteRecordRequest) error {
	if _, err := owner.Parse(req.Marker); err != nil {
		return invalid("ownership marker is malformed")
	}
	name := dnsname.Canonical(req.Name)
	recType := strings.ToUpper(req.Type)
	p, err := a.openZone(ctx, zone)
	if err != nil {
		return err
	}
	all, err := freshRecords(ctx, p)
	if err != nil {
		return a.protocolError("read records", err)
	}
	markerName := owner.MarkerName(name)
	marker, ok := indexRecords(all)[setKey(markerName, "TXT")]
	if !ok {
		return notOwned("no ownership marker for record")
	}
	remaining := make([]string, 0, len(marker.Values))
	found := false
	for _, v := range marker.Values {
		if mt, parsed := parseType(v); parsed && mt == recType {
			if v != req.Marker {
				return notOwned("ownership marker does not match")
			}
			found = true
			continue
		}
		remaining = append(remaining, v)
	}
	if !found {
		return notOwned("ownership marker does not match")
	}
	if err := p.DeleteRecords(ctx, []managerapi.Record{{Name: name, Type: recType}}); err != nil {
		return a.protocolError("delete record", err)
	}
	if len(remaining) == 0 {
		if err := p.DeleteRecords(ctx, []managerapi.Record{{Name: markerName, Type: "TXT"}}); err != nil {
			return a.protocolError("delete marker", err)
		}
		return nil
	}
	if err := p.PutRecords(ctx, []managerapi.Record{{Name: markerName, Type: "TXT", TTL: marker.TTL, Values: remaining}}); err != nil {
		return a.protocolError("update marker", err)
	}
	return nil
}

// PutHosted implements managerapi.Manager. Provider zones take records, not
// hosted zone content.
func (a *adapter) PutHosted(context.Context, string, managerapi.HostedZone) (managerapi.HostedResponse, error) {
	return managerapi.HostedResponse{}, &managerapi.Error{
		Code:    managerapi.CodeProviderError,
		Message: "provider zones take records, not hosted zone content",
	}
}

func (a *adapter) openZone(ctx context.Context, zone string) (Provider, error) {
	p, err := a.open(ctx, zone)
	if err != nil {
		return nil, a.protocolError("open zone", err)
	}
	return p, nil
}

// protocolError passes protocol errors through and turns anything else into a
// provider_error with a fixed message, so provider text (which may name hosts)
// never reaches the hub. The detail goes to the manager log only.
func (a *adapter) protocolError(op string, err error) error {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me
	}
	a.log.Error("provider call failed", "op", op, "error", err)
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: op + " failed at the provider"}
}

func invalid(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: msg}
}

func notOwned(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeNotOwned, Message: msg}
}

func setKey(name, recordType string) string {
	return dnsname.Canonical(name) + " " + strings.ToUpper(recordType)
}

func indexRecords(all []managerapi.Record) map[string]managerapi.Record {
	index := make(map[string]managerapi.Record, len(all))
	for _, r := range all {
		index[setKey(r.Name, r.Type)] = r
	}
	return index
}

// parseType returns the record type a marker value names, and false when the
// value is not a marker.
func parseType(value string) (string, bool) {
	m, err := owner.Parse(value)
	if err != nil {
		return "", false
	}
	return m.Type, true
}

// CredentialsError is the credentials_rejected error a provider returns when
// the credentials Secret is incomplete or unusable. msg names keys, never
// their values.
func CredentialsError(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: msg}
}

// freshRecords reads the records of p from the provider, skipping a read
// cache: a write that checks ownership never decides on a cached list.
func freshRecords(ctx context.Context, p Provider) ([]managerapi.Record, error) {
	if f, ok := p.(freshReader); ok {
		return f.GetRecordsFresh(ctx)
	}
	return p.GetRecords(ctx)
}
