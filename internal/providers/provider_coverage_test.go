package providers

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

var errCoverageBackend = errors.New("token abc123 rejected by host ns.internal")

// faultProvider wraps memProvider and fails calls on demand. A nil hook lets
// the call through to the in-memory store.
type faultProvider struct {
	*memProvider
	getErr error
	putErr func([]managerapi.Record) error
	delErr func([]managerapi.Record) error
}

func (f *faultProvider) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.memProvider.GetRecords(ctx)
}

func (f *faultProvider) PutRecords(ctx context.Context, recs []managerapi.Record) error {
	if f.putErr != nil {
		if err := f.putErr(recs); err != nil {
			return err
		}
	}
	return f.memProvider.PutRecords(ctx, recs)
}

func (f *faultProvider) DeleteRecords(ctx context.Context, recs []managerapi.Record) error {
	if f.delErr != nil {
		if err := f.delErr(recs); err != nil {
			return err
		}
	}
	return f.memProvider.DeleteRecords(ctx, recs)
}

func failAll([]managerapi.Record) error { return errCoverageBackend }

// onlyTXT applies fail only to calls whose first record is a TXT record, which
// is how the adapter writes and deletes ownership markers.
func onlyTXT(fail func([]managerapi.Record) error) func([]managerapi.Record) error {
	return func(recs []managerapi.Record) error {
		if len(recs) > 0 && recs[0].Type == "TXT" {
			return fail(recs)
		}
		return nil
	}
}

func newFault() *faultProvider {
	return &faultProvider{memProvider: newMem()}
}

// assertProviderError checks err is a provider_error that does not carry the
// provider's own text.
func assertProviderError(t *testing.T, err error) {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) {
		t.Fatalf("error %v is not *managerapi.Error", err)
	}
	if me.Code != managerapi.CodeProviderError {
		t.Fatalf("code = %q, want provider_error", me.Code)
	}
	if strings.Contains(me.Message, "abc123") || strings.Contains(me.Message, "ns.internal") {
		t.Fatalf("provider detail leaked: %q", me.Message)
	}
}

func TestManagerForNilLoggerUsesDefault(t *testing.T) {
	m := ManagerFor("fake", "2.0.0", func(context.Context, string) (Provider, error) {
		return newMem(), nil
	}, nil)
	h, err := m.Health(t.Context())
	if err != nil || h != (managerapi.HealthResponse{Provider: "fake", Version: "2.0.0", Instance: managerapi.ProcessInstance()}) {
		t.Fatalf("Health = %+v, %v", h, err)
	}
}

func TestCheckZoneFailures(t *testing.T) {
	cases := []struct {
		name string
		mgr  managerapi.Manager
		want string // empty means a provider_error
	}{
		{
			name: "zone error from factory passes through",
			mgr:  testManager(nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "no zone"}),
			want: managerapi.CodeZoneNotFound,
		},
		{
			name: "unknown factory error becomes provider_error",
			mgr:  testManager(nil, errCoverageBackend),
		},
		{
			name: "probe write fails",
			mgr:  testManager(&faultProvider{memProvider: newMem(), putErr: failAll}, nil),
		},
		{
			name: "probe delete fails",
			mgr:  testManager(&faultProvider{memProvider: newMem(), delErr: failAll}, nil),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.mgr.CheckZone(t.Context(), "example.com")
			if err == nil {
				t.Fatal("CheckZone succeeded, want an error")
			}
			if tc.want != "" {
				if got := codeOf(t, err); got != tc.want {
					t.Fatalf("code = %q, want %q", got, tc.want)
				}
				return
			}
			assertProviderError(t, err)
		})
	}
}

func TestRecordsReturnsOnlyTheRequestedSet(t *testing.T) {
	p := newMem()
	p.sets[p.key("play.example.com", "A")] = managerapi.Record{Name: "play.example.com", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}
	p.sets[p.key("play.example.com", "AAAA")] = managerapi.Record{Name: "play.example.com", Type: "AAAA", TTL: 300, Values: []string{"2001:db8::7"}}
	m := testManager(p, nil)

	resp, err := m.Records(t.Context(), "example.com", "PLAY.example.com.", "a")
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if len(resp.Records) != 1 || resp.Records[0].Type != "A" || resp.Records[0].Values[0] != "198.51.100.7" {
		t.Fatalf("Records = %+v, want only the A set", resp.Records)
	}

	none, err := m.Records(t.Context(), "example.com", "absent.example.com", "A")
	if err != nil || len(none.Records) != 0 {
		t.Fatalf("Records for absent name = %+v, %v; want an empty list", none, err)
	}
}

func TestRecordsReadFailureBecomesProviderError(t *testing.T) {
	p := newFault()
	p.getErr = errCoverageBackend
	_, err := testManager(p, nil).Records(t.Context(), "example.com", "play.example.com", "A")
	assertProviderError(t, err)
}

func TestOwnedFailuresAndOrphanMarkers(t *testing.T) {
	t.Run("factory error passes through", func(t *testing.T) {
		m := testManager(nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "no zone"})
		if _, err := m.Owned(t.Context(), "example.com", "cluster-a"); codeOf(t, err) != managerapi.CodeZoneNotFound {
			t.Fatalf("Owned error = %v, want zone_not_found", err)
		}
	})

	t.Run("read failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		p.getErr = errCoverageBackend
		_, err := testManager(p, nil).Owned(t.Context(), "example.com", "cluster-a")
		assertProviderError(t, err)
	})

	t.Run("marker without its record is skipped", func(t *testing.T) {
		p := newMem()
		markerName := owner.MarkerName("ghost.example.com")
		p.sets[p.key(markerName, "TXT")] = managerapi.Record{
			Name:   markerName,
			Type:   "TXT",
			TTL:    300,
			Values: []string{marker("cluster-a", "mc", "A")},
		}
		owned, err := testManager(p, nil).Owned(t.Context(), "example.com", "cluster-a")
		if err != nil {
			t.Fatalf("Owned: %v", err)
		}
		if len(owned.Records) != 0 || len(owned.Markers) != 0 {
			t.Fatalf("Owned = %+v, want nothing for a marker with no record", owned)
		}
	})
}

func TestPutRecordRejectsMismatchedOrIncompleteRequests(t *testing.T) {
	mk := marker("cluster-a", "mc", "A")
	t.Run("record type differs from marker type", func(t *testing.T) {
		m := testManager(newMem(), nil)
		err := put(t, m, "play.example.com", "AAAA", "2001:db8::7", mk)
		if codeOf(t, err) != managerapi.CodeInvalidRequest {
			t.Fatalf("PutRecord = %v, want invalid_request", err)
		}
	})

	t.Run("empty record name", func(t *testing.T) {
		m := testManager(newMem(), nil)
		err := put(t, m, "", "A", "198.51.100.7", mk)
		if codeOf(t, err) != managerapi.CodeInvalidRequest {
			t.Fatalf("PutRecord = %v, want invalid_request", err)
		}
	})

	t.Run("no record values", func(t *testing.T) {
		m := testManager(newMem(), nil)
		_, err := m.PutRecord(t.Context(), "example.com", managerapi.PutRecordRequest{
			Record: managerapi.Record{Name: "play.example.com", Type: "A", TTL: 300},
			Marker: mk,
		})
		if codeOf(t, err) != managerapi.CodeInvalidRequest {
			t.Fatalf("PutRecord = %v, want invalid_request", err)
		}
	})
}

func TestPutRecordFailures(t *testing.T) {
	mk := marker("cluster-a", "mc", "A")

	t.Run("factory error passes through", func(t *testing.T) {
		m := testManager(nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound})
		if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); codeOf(t, err) != managerapi.CodeZoneNotFound {
			t.Fatalf("PutRecord = %v, want zone_not_found", err)
		}
	})

	t.Run("read failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		p.getErr = errCoverageBackend
		assertProviderError(t, put(t, testManager(p, nil), "play.example.com", "A", "198.51.100.7", mk))
	})

	t.Run("write failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		p.putErr = failAll
		assertProviderError(t, put(t, testManager(p, nil), "play.example.com", "A", "198.51.100.7", mk))
	})
}

func TestDeleteRecordFailures(t *testing.T) {
	mk := marker("cluster-a", "mc", "A")

	t.Run("malformed marker is refused", func(t *testing.T) {
		m := testManager(newMem(), nil)
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: "garbage",
		})
		if codeOf(t, err) != managerapi.CodeInvalidRequest {
			t.Fatalf("DeleteRecord = %v, want invalid_request", err)
		}
	})

	t.Run("factory error passes through", func(t *testing.T) {
		m := testManager(nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound})
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		if codeOf(t, err) != managerapi.CodeZoneNotFound {
			t.Fatalf("DeleteRecord = %v, want zone_not_found", err)
		}
	})

	t.Run("unknown factory error becomes provider_error", func(t *testing.T) {
		m := testManager(nil, errCoverageBackend)
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		assertProviderError(t, err)
	})

	t.Run("read failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		p.getErr = errCoverageBackend
		err := testManager(p, nil).DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		assertProviderError(t, err)
	})

	t.Run("no ownership marker means not owned", func(t *testing.T) {
		err := testManager(newMem(), nil).DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		if codeOf(t, err) != managerapi.CodeNotOwned {
			t.Fatalf("DeleteRecord = %v, want not_owned", err)
		}
	})

	t.Run("marker holds only another type", func(t *testing.T) {
		p := newMem()
		markerName := owner.MarkerName("play.example.com")
		p.sets[p.key(markerName, "TXT")] = managerapi.Record{
			Name:   markerName,
			Type:   "TXT",
			TTL:    300,
			Values: []string{marker("cluster-a", "mc", "AAAA")},
		}
		err := testManager(p, nil).DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		if codeOf(t, err) != managerapi.CodeNotOwned {
			t.Fatalf("DeleteRecord = %v, want not_owned", err)
		}
	})

	t.Run("record delete failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		m := testManager(p, nil)
		if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
			t.Fatalf("setup put: %v", err)
		}
		p.delErr = failAll
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		assertProviderError(t, err)
	})

	t.Run("marker delete failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		m := testManager(p, nil)
		if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
			t.Fatalf("setup put: %v", err)
		}
		// Only the TXT marker removal fails; the A record delete goes through.
		p.delErr = onlyTXT(failAll)
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		assertProviderError(t, err)
	})

	t.Run("marker update failure becomes provider_error", func(t *testing.T) {
		p := newFault()
		m := testManager(p, nil)
		if err := put(t, m, "play.example.com", "A", "198.51.100.7", mk); err != nil {
			t.Fatalf("setup put: %v", err)
		}
		if err := put(t, m, "play.example.com", "AAAA", "2001:db8::7", marker("cluster-a", "mc", "AAAA")); err != nil {
			t.Fatalf("setup put AAAA: %v", err)
		}
		// The A value is removed but the AAAA value must stay, so the marker
		// is rewritten rather than deleted; that rewrite fails.
		p.putErr = onlyTXT(failAll)
		err := m.DeleteRecord(t.Context(), "example.com", managerapi.DeleteRecordRequest{
			Name: "play.example.com", Type: "A", Marker: mk,
		})
		assertProviderError(t, err)
	})
}

func TestPutHostedIsRefused(t *testing.T) {
	_, err := testManager(newMem(), nil).PutHosted(t.Context(), "example.com", managerapi.HostedZone{})
	if codeOf(t, err) != managerapi.CodeProviderError {
		t.Fatalf("PutHosted = %v, want provider_error", err)
	}
}
