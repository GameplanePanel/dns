package managerclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// credFake is a fakeManager that also implements CredentialsDeleter.
type credFake struct {
	fakeManager
	zones []string
}

func (f *credFake) DeleteCredentials(_ context.Context, zone string) error {
	f.zones = append(f.zones, zone)
	return f.err
}

func newCredServer(t *testing.T, m managerapi.Manager) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(managerapi.NewHandler(m))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestDeleteCredentialsRoundTrip(t *testing.T) {
	f := &credFake{}
	c := newCredServer(t, f)
	if err := c.DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if len(f.zones) != 1 || f.zones[0] != "example.com" {
		t.Fatalf("manager saw zones %q, want [example.com]", f.zones)
	}
}

func TestDeleteCredentialsErrorCodesCrossTheWire(t *testing.T) {
	for _, code := range []string{managerapi.CodeInvalidRequest, managerapi.CodeProviderError, managerapi.CodeNotSupported} {
		t.Run(code, func(t *testing.T) {
			c := newCredServer(t, &credFake{fakeManager: fakeManager{err: &managerapi.Error{Code: code, Message: "boom"}}})
			err := c.DeleteCredentials(context.Background(), "example.com")
			var me *managerapi.Error
			if !errors.As(err, &me) || me.Code != code || me.Message != "boom" {
				t.Fatalf("DeleteCredentials error = %v, want code %s", err, code)
			}
		})
	}
}

func TestDeleteCredentialsNotSupportedByManager(t *testing.T) {
	c := newCredServer(t, &fakeManager{})
	err := c.DeleteCredentials(context.Background(), "example.com")
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeNotSupported {
		t.Fatalf("DeleteCredentials error = %v, want not_supported", err)
	}
}

func TestDeleteCredentialsOlderManagerPlain404(t *testing.T) {
	// A manager that predates the route answers the mux's plain-text 404.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	err = c.DeleteCredentials(context.Background(), "example.com")
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeNotSupported {
		t.Fatalf("DeleteCredentials error = %v, want not_supported", err)
	}
}

func TestDeleteCredentialsOtherPlainStatusStaysProviderError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "oops", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	err = c.DeleteCredentials(context.Background(), "example.com")
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeProviderError {
		t.Fatalf("DeleteCredentials error = %v, want provider_error", err)
	}
}

func TestDeleteCredentialsUsesDeleteOnCredentialsPath(t *testing.T) {
	var method, path string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.DeleteCredentials(context.Background(), "a/b"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if method != http.MethodDelete || path != "/v1/zones/a%2Fb/credentials" {
		t.Fatalf("request = %s %s, want DELETE /v1/zones/a%%2Fb/credentials", method, path)
	}
}
