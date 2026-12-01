package managerapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// credFake is a fakeManager that also implements CredentialsDeleter.
type credFake struct {
	fakeManager
	delErr error
	zones  []string
}

func (f *credFake) DeleteCredentials(_ context.Context, zone string) error {
	f.zones = append(f.zones, zone)
	return f.delErr
}

func TestStatusMappingNotSupported(t *testing.T) {
	if got := statusFor(CodeNotSupported); got != http.StatusNotFound {
		t.Fatalf("statusFor(%q) = %d, want 404", CodeNotSupported, got)
	}
}

func TestHandlerDeleteCredentialsReturns204(t *testing.T) {
	f := &credFake{}
	rec := httptest.NewRecorder()
	NewHandler(f).ServeHTTP(rec, mustRequest(t, http.MethodDelete, "/v1/zones/example.com/credentials"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", rec.Code)
	}
	if len(f.zones) != 1 || f.zones[0] != "example.com" {
		t.Fatalf("DeleteCredentials zones = %q, want [example.com]", f.zones)
	}
}

func TestHandlerDeleteCredentialsNotSupported(t *testing.T) {
	rec := httptest.NewRecorder()
	NewHandler(&fakeManager{}).ServeHTTP(rec, mustRequest(t, http.MethodDelete, "/v1/zones/example.com/credentials"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
	var body Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != CodeNotSupported {
		t.Fatalf("body %q (%v), want code %s", rec.Body.String(), err, CodeNotSupported)
	}
}

func TestHandlerDeleteCredentialsErrors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{&Error{Code: CodeInvalidRequest, Message: "zone is not being removed"}, http.StatusBadRequest, CodeInvalidRequest},
		{errors.New("secret token=abc123 forbidden"), http.StatusBadGateway, CodeProviderError},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		NewHandler(&credFake{delErr: tc.err}).ServeHTTP(rec, mustRequest(t, http.MethodDelete, "/v1/zones/example.com/credentials"))
		if rec.Code != tc.status {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.status)
		}
		var body Error
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != tc.code {
			t.Errorf("%v: body %q (%v), want code %s", tc.err, rec.Body.String(), err, tc.code)
		}
		if tc.code == CodeProviderError && body.Message != "provider request failed" {
			t.Errorf("non-protocol error text echoed: %q", body.Message)
		}
	}
}
