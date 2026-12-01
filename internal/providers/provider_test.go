package providers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

// memProvider is an in-memory Provider keyed by name and type.
type memProvider struct {
	origin string
	sets   map[string]managerapi.Record
	err    error
}

func newMem() *memProvider {
	return &memProvider{origin: "example.com", sets: map[string]managerapi.Record{}}
}

func (m *memProvider) key(name, typ string) string { return strings.ToLower(name) + " " + typ }

func (m *memProvider) Origin() string { return m.origin }

func (m *memProvider) GetRecords(context.Context) ([]managerapi.Record, error) {
	if m.err != nil {
		return nil, m.err
	}
	out := make([]managerapi.Record, 0, len(m.sets))
	for _, r := range m.sets {
		out = append(out, r)
	}
	return out, nil
}

func (m *memProvider) PutRecords(_ context.Context, recs []managerapi.Record) error {
	if m.err != nil {
		return m.err
	}
	for _, r := range recs {
		m.sets[m.key(r.Name, r.Type)] = r
	}
	return nil
}

func (m *memProvider) DeleteRecords(_ context.Context, recs []managerapi.Record) error {
	if m.err != nil {
		return m.err
	}
	for _, r := range recs {
		delete(m.sets, m.key(r.Name, r.Type))
	}
	return nil
}

func (m *memProvider) has(name, typ string) bool {
	_, ok := m.sets[m.key(name, typ)]
	return ok
}

func testManager(p Provider, err error) managerapi.Manager {
	return ManagerFor("fake", "1.0.0", func(context.Context, string) (Provider, error) { return p, err },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func marker(cluster, ref, typ string) string {
	return owner.Marker{Cluster: cluster, Namespace: "games", Name: ref, Type: typ}.String()
}

func put(t *testing.T, m managerapi.Manager, name, typ, value, mk string) error {
	t.Helper()
	_, err := m.PutRecord(context.Background(), "example.com", managerapi.PutRecordRequest{
		Record: managerapi.Record{Name: name, Type: typ, TTL: 300, Values: []string{value}},
		Marker: mk,
	})
	return err
}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) {
		t.Fatalf("error %v is not *managerapi.Error", err)
	}
	return me.Code
}

func TestPutWritesRecordAndMarker(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	mk := marker("cluster-a", "mc", "A")
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
		t.Fatalf("PutRecord: %v", err)
	}
	if !p.has("play.example.com", "A") || !p.has(owner.MarkerName("play.example.com"), "TXT") {
		t.Fatalf("record or marker missing: %+v", p.sets)
	}
	owned, err := m.Owned(context.Background(), "example.com", "cluster-a")
	if err != nil || len(owned.Records) != 1 || owned.Markers[0] != mk {
		t.Fatalf("Owned = %+v, %v", owned, err)
	}
	other, _ := m.Owned(context.Background(), "example.com", "cluster-b")
	if len(other.Records) != 0 {
		t.Fatalf("other cluster owns %+v", other.Records)
	}
}

func TestPutKeepsOtherTypesMarkerValues(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", marker("cluster-a", "mc", "A")); err != nil {
		t.Fatal(err)
	}
	if err := put(t, m, "play.example.com", "AAAA", "2001:db8::7", marker("cluster-a", "mc", "AAAA")); err != nil {
		t.Fatal(err)
	}
	owned, err := m.Owned(context.Background(), "example.com", "cluster-a")
	if err != nil || len(owned.Records) != 2 {
		t.Fatalf("Owned = %+v, %v; want both A and AAAA", owned, err)
	}
}

func TestPutRefusesOtherClusterAndUnownedRecords(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", marker("cluster-a", "mc", "A")); err != nil {
		t.Fatal(err)
	}
	err := put(t, m, "play.example.com", "A", "203.0.113.9", marker("cluster-b", "mc", "A"))
	if codeOf(t, err) != managerapi.CodeNotOwned {
		t.Fatalf("other cluster put: %v, want not_owned", err)
	}

	p2 := newMem()
	p2.sets[p2.key("web.example.com", "A")] = managerapi.Record{Name: "web.example.com", Type: "A", TTL: 300, Values: []string{"192.0.2.1"}}
	err = put(t, testManager(p2, nil), "web.example.com", "A", "198.51.100.7", marker("cluster-a", "mc", "A"))
	if codeOf(t, err) != managerapi.CodeNotOwned {
		t.Fatalf("unowned record put: %v, want not_owned", err)
	}
}

func TestPutAllowsHandOverWithinCluster(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", marker("cluster-a", "mc", "A")); err != nil {
		t.Fatal(err)
	}
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", marker("cluster-a", "other", "A")); err != nil {
		t.Fatalf("hand-over: %v", err)
	}
	owned, _ := m.Owned(context.Background(), "example.com", "cluster-a")
	if len(owned.Markers) != 1 || owned.Markers[0] != marker("cluster-a", "other", "A") {
		t.Fatalf("after hand-over Owned = %+v", owned)
	}
}

func TestPutRejectsMalformedMarker(t *testing.T) {
	m := testManager(newMem(), nil)
	err := put(t, m, "play.example.com", "A", "198.51.100.7", "garbage")
	if codeOf(t, err) != managerapi.CodeInvalidRequest {
		t.Fatalf("malformed marker: %v, want invalid_request", err)
	}
}

func TestDeleteRequiresMatchingMarker(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	mk := marker("cluster-a", "mc", "A")
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
		t.Fatal(err)
	}
	err := m.DeleteRecord(context.Background(), "example.com", managerapi.DeleteRecordRequest{
		Name: "play.example.com", Type: "A", Marker: marker("cluster-b", "mc", "A"),
	})
	if codeOf(t, err) != managerapi.CodeNotOwned {
		t.Fatalf("wrong marker delete: %v, want not_owned", err)
	}
	if !p.has("play.example.com", "A") {
		t.Fatal("record removed despite wrong marker")
	}
}

func TestDeleteRemovesRecordAndMarker(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	mk := marker("cluster-a", "mc", "A")
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteRecord(context.Background(), "example.com", managerapi.DeleteRecordRequest{
		Name: "play.example.com", Type: "A", Marker: mk,
	}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	if p.has("play.example.com", "A") || p.has(owner.MarkerName("play.example.com"), "TXT") {
		t.Fatalf("record or marker left behind: %+v", p.sets)
	}
}

func TestDeleteKeepsOtherTypesMarkerValue(t *testing.T) {
	p := newMem()
	m := testManager(p, nil)
	mkA := marker("cluster-a", "mc", "A")
	mkAAAA := marker("cluster-a", "mc", "AAAA")
	if err := put(t, m, "play.example.com", "A", "198.51.100.7", mkA); err != nil {
		t.Fatal(err)
	}
	if err := put(t, m, "play.example.com", "AAAA", "2001:db8::7", mkAAAA); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteRecord(context.Background(), "example.com", managerapi.DeleteRecordRequest{
		Name: "play.example.com", Type: "A", Marker: mkA,
	}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	owned, _ := m.Owned(context.Background(), "example.com", "cluster-a")
	if len(owned.Records) != 1 || owned.Records[0].Type != "AAAA" || owned.Markers[0] != mkAAAA {
		t.Fatalf("after delete Owned = %+v", owned)
	}
}

func TestCheckZoneLeavesNoProbeRecord(t *testing.T) {
	p := newMem()
	resp, err := testManager(p, nil).CheckZone(context.Background(), "example.com")
	if err != nil || !resp.OK {
		t.Fatalf("CheckZone = %+v, %v", resp, err)
	}
	if len(p.sets) != 0 {
		t.Fatalf("probe record left behind: %+v", p.sets)
	}
}

func TestOpenErrorPassesThroughAndUnknownErrorsHideDetail(t *testing.T) {
	m := testManager(nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "no such zone"})
	if _, err := m.Records(context.Background(), "z", "n", "A"); codeOf(t, err) != managerapi.CodeZoneNotFound {
		t.Fatalf("open error: %v, want zone_not_found", err)
	}

	p := newMem()
	p.err = errors.New("token abc123 rejected by host ns.internal")
	_, err := testManager(p, nil).Records(context.Background(), "example.com", "n.example.com", "A")
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeProviderError {
		t.Fatalf("provider failure: %v, want provider_error", err)
	}
	if strings.Contains(me.Message, "abc123") || strings.Contains(me.Message, "ns.internal") {
		t.Fatalf("provider detail leaked: %q", me.Message)
	}
}

func TestHealthReportsProviderAndVersion(t *testing.T) {
	h, err := testManager(newMem(), nil).Health(context.Background())
	if err != nil || h != (managerapi.HealthResponse{Provider: "fake", Version: "1.0.0", Instance: managerapi.ProcessInstance()}) {
		t.Fatalf("Health = %+v, %v", h, err)
	}
}
