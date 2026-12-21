package managerapi

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerLogsNonProtocolErrors(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	h := NewHandler(&credFake{delErr: errors.New("secrets is forbidden")})
	h.ServeHTTP(httptest.NewRecorder(), mustRequest(t, http.MethodDelete, "/v1/zones/example.com/credentials"))

	for _, want := range []string{"secrets is forbidden", "method=DELETE", "path=/v1/zones/example.com/credentials"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %q does not hold %q", logs.String(), want)
		}
	}
}
