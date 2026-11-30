package managerapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatusMapping(t *testing.T) {
	cases := map[string]int{
		CodeCredentialsRejected: http.StatusUnauthorized,
		CodeZoneNotFound:        http.StatusNotFound,
		CodeNoWritePermission:   http.StatusForbidden,
		CodeRateLimited:         http.StatusTooManyRequests,
		CodeNotOwned:            http.StatusConflict,
		CodeProviderError:       http.StatusBadGateway,
		CodeInvalidRequest:      http.StatusBadRequest,
		CodeBodyTooLarge:        http.StatusRequestEntityTooLarge,
		"something_else":        http.StatusBadGateway,
	}
	for code, want := range cases {
		if got := statusFor(code); got != want {
			t.Errorf("statusFor(%q) = %d, want %d", code, got, want)
		}
	}
}

func TestHandlerStatusAndBodyPerCode(t *testing.T) {
	cases := []struct {
		code   string
		status int
	}{
		{CodeCredentialsRejected, 401},
		{CodeZoneNotFound, 404},
		{CodeNoWritePermission, 403},
		{CodeRateLimited, 429},
		{CodeNotOwned, 409},
		{CodeProviderError, 502},
	}
	for _, tc := range cases {
		h := NewHandler(&fakeManager{err: &Error{Code: tc.code, Message: "m"}})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, mustRequest(t, http.MethodGet, "/v1/health"))
		if rec.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.code, rec.Code, tc.status)
		}
		var body Error
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != tc.code {
			t.Errorf("%s: body %q (%v)", tc.code, rec.Body.String(), err)
		}
	}
}

func TestHandlerRetryAfterHeader(t *testing.T) {
	h := NewHandler(&fakeManager{err: &Error{Code: CodeRateLimited, RetryAfterSeconds: 12}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, mustRequest(t, http.MethodGet, "/v1/health"))
	if got := rec.Header().Get("Retry-After"); got != "12" {
		t.Fatalf("Retry-After = %q, want 12", got)
	}
}

func TestHandlerRejectsMissingQueryAndFields(t *testing.T) {
	h := NewHandler(&fakeManager{})
	for _, target := range []string{
		"/v1/zones/example.com/records",
		"/v1/zones/example.com/records?name=x",
		"/v1/zones/example.com/owned",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, mustRequest(t, http.MethodGet, target))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400", target, rec.Code)
		}
	}

	bodies := map[string]string{
		"put missing marker": `{"record":{"name":"a","type":"A"}}`,
		"put missing type":   `{"record":{"name":"a"},"marker":"m"}`,
		"put not json":       `{"record":`,
	}
	for name, body := range bodies {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/zones/example.com/records", strings.NewReader(body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/zones/example.com/records",
		strings.NewReader(`{"name":"a","type":"A"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("delete without marker: status %d, want 400", rec.Code)
	}
}

func TestHandlerDeleteReturns204(t *testing.T) {
	h := NewHandler(&fakeManager{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/zones/example.com/records",
		strings.NewReader(`{"name":"a","type":"A","marker":"m"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", rec.Code)
	}
}

func TestHandlerBodyLimits(t *testing.T) {
	h := NewHandler(&fakeManager{})

	// Records routes: a body over 2 MiB is refused with 413.
	big := `{"record":{"name":"a","type":"TXT","ttl":60,"values":["` +
		strings.Repeat("x", 3<<20) + `"]},"marker":"m"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/zones/example.com/records", strings.NewReader(big)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("records body: status %d, want 413", rec.Code)
	}

	// Hosted route accepts the same 3 MiB body (its limit is 8 MiB).
	hosted := `{"serial":1,"soa":{},"ns":[],"records":[{"name":"a","type":"TXT","ttl":60,"values":["` +
		strings.Repeat("x", 3<<20) + `"]}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/hosted/example.com", bytes.NewBufferString(hosted)))
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted body: status %d, want 200", rec.Code)
	}
}
