package managerclient

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// fakeManager echoes its inputs back in the responses so a round trip proves
// every field crossed the wire. When err is set, every call returns it.
type fakeManager struct {
	err error
}

func (f *fakeManager) Health(context.Context) (managerapi.HealthResponse, error) {
	if f.err != nil {
		return managerapi.HealthResponse{}, f.err
	}
	return managerapi.HealthResponse{Provider: "fake", Version: "1.2.3"}, nil
}

func (f *fakeManager) CheckZone(_ context.Context, zone string) (managerapi.CheckResponse, error) {
	if f.err != nil {
		return managerapi.CheckResponse{}, f.err
	}
	return managerapi.CheckResponse{OK: zone != ""}, nil
}

func (f *fakeManager) Records(_ context.Context, zone, name, recordType string) (managerapi.RecordsResponse, error) {
	if f.err != nil {
		return managerapi.RecordsResponse{}, f.err
	}
	return managerapi.RecordsResponse{Records: []managerapi.Record{{Name: name, Type: recordType, TTL: 300, Values: []string{zone}}}}, nil
}

func (f *fakeManager) Owned(_ context.Context, zone, cluster string) (managerapi.OwnedResponse, error) {
	if f.err != nil {
		return managerapi.OwnedResponse{}, f.err
	}
	return managerapi.OwnedResponse{
		Records: []managerapi.Record{{Name: zone, Type: "A", TTL: 60, Values: []string{cluster}}},
		Markers: []string{"v=1;cluster=" + cluster + ";ref=games/mc;type=A"},
	}, nil
}

func (f *fakeManager) PutRecord(_ context.Context, _ string, req managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	if f.err != nil {
		return managerapi.PutRecordResponse{}, f.err
	}
	return managerapi.PutRecordResponse{Applied: req.Record}, nil
}

func (f *fakeManager) DeleteRecord(context.Context, string, managerapi.DeleteRecordRequest) error {
	return f.err
}

func (f *fakeManager) PutHosted(_ context.Context, _ string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	if f.err != nil {
		return managerapi.HostedResponse{}, f.err
	}
	return managerapi.HostedResponse{Serial: content.Serial}, nil
}

// newFakeServer serves a fakeManager over TLS and returns a Client for it.
func newFakeServer(t *testing.T, f *fakeManager) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(managerapi.NewHandler(f))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}
