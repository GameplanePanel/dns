package managerapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeManager echoes its inputs back in the responses so a round trip proves
// every field crossed the wire. When err is set, every call returns it.
type fakeManager struct {
	err error
}

func (f *fakeManager) Health(context.Context) (HealthResponse, error) {
	if f.err != nil {
		return HealthResponse{}, f.err
	}
	return HealthResponse{Provider: "fake", Version: "1.2.3"}, nil
}

func (f *fakeManager) CheckZone(_ context.Context, zone string) (CheckResponse, error) {
	if f.err != nil {
		return CheckResponse{}, f.err
	}
	return CheckResponse{OK: zone != ""}, nil
}

func (f *fakeManager) Records(_ context.Context, zone, name, recordType string) (RecordsResponse, error) {
	if f.err != nil {
		return RecordsResponse{}, f.err
	}
	return RecordsResponse{Records: []Record{{Name: name, Type: recordType, TTL: 300, Values: []string{zone}}}}, nil
}

func (f *fakeManager) Owned(_ context.Context, zone, cluster string) (OwnedResponse, error) {
	if f.err != nil {
		return OwnedResponse{}, f.err
	}
	return OwnedResponse{
		Records: []Record{{Name: zone, Type: "A", TTL: 60, Values: []string{cluster}}},
		Markers: []string{"v=1;cluster=" + cluster + ";ref=games/mc;type=A"},
	}, nil
}

func (f *fakeManager) PutRecord(_ context.Context, _ string, req PutRecordRequest) (PutRecordResponse, error) {
	if f.err != nil {
		return PutRecordResponse{}, f.err
	}
	return PutRecordResponse{Applied: req.Record}, nil
}

func (f *fakeManager) DeleteRecord(context.Context, string, DeleteRecordRequest) error {
	return f.err
}

func (f *fakeManager) PutHosted(_ context.Context, _ string, content HostedZone) (HostedResponse, error) {
	if f.err != nil {
		return HostedResponse{}, f.err
	}
	return HostedResponse{Serial: content.Serial}, nil
}

// newFakeServer serves a fakeManager over plain HTTP and returns a Client for it.
func newFakeServer(t *testing.T, f *fakeManager) *Client {
	t.Helper()
	srv := httptest.NewServer(NewHandler(f))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func mustRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return req
}
