package managerapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
)

const (
	maxRequestBytes = 2 << 20
	maxHostedBytes  = 8 << 20
)

// NewHandler serves the protocol routes of contracts/manager-api.md for m.
// Errors from m are written as JSON *Error bodies with the status from
// statusFor. Errors that are not *Error are logged and become a generic
// provider_error, so provider messages that could carry credentials are never
// echoed.
func NewHandler(m Manager) http.Handler {
	h := &handler{m: m}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", h.health)
	mux.HandleFunc("POST /v1/zones/{zone}/check", h.check)
	mux.HandleFunc("GET /v1/zones/{zone}/records", h.records)
	mux.HandleFunc("PUT /v1/zones/{zone}/records", h.putRecord)
	mux.HandleFunc("DELETE /v1/zones/{zone}/records", h.deleteRecord)
	mux.HandleFunc("GET /v1/zones/{zone}/owned", h.owned)
	mux.HandleFunc("DELETE /v1/zones/{zone}/credentials", h.deleteCredentials)
	mux.HandleFunc("PUT /v1/hosted/{zone}", h.putHosted)
	return mux
}

type handler struct {
	m Manager
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	out, err := h.m.Health(r.Context())
	respond(w, r, out, err)
}

func (h *handler) check(w http.ResponseWriter, r *http.Request) {
	out, err := h.m.CheckZone(r.Context(), r.PathValue("zone"))
	respond(w, r, out, err)
}

func (h *handler) records(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	recordType := r.URL.Query().Get("type")
	if name == "" || recordType == "" {
		writeError(w, r, &Error{Code: CodeInvalidRequest, Message: "name and type query parameters are required"})
		return
	}
	out, err := h.m.Records(r.Context(), r.PathValue("zone"), name, recordType)
	respond(w, r, out, err)
}

func (h *handler) owned(w http.ResponseWriter, r *http.Request) {
	cluster := r.URL.Query().Get("cluster")
	if cluster == "" {
		writeError(w, r, &Error{Code: CodeInvalidRequest, Message: "cluster query parameter is required"})
		return
	}
	out, err := h.m.Owned(r.Context(), r.PathValue("zone"), cluster)
	respond(w, r, out, err)
}

func (h *handler) putRecord(w http.ResponseWriter, r *http.Request) {
	var req PutRecordRequest
	if !decodeBody(w, r, maxRequestBytes, &req) {
		return
	}
	if req.Record.Name == "" || req.Record.Type == "" || req.Marker == "" {
		writeError(w, r, &Error{Code: CodeInvalidRequest, Message: "record name, record type and marker are required"})
		return
	}
	out, err := h.m.PutRecord(r.Context(), r.PathValue("zone"), req)
	respond(w, r, out, err)
}

func (h *handler) deleteRecord(w http.ResponseWriter, r *http.Request) {
	var req DeleteRecordRequest
	if !decodeBody(w, r, maxRequestBytes, &req) {
		return
	}
	if req.Name == "" || req.Type == "" || req.Marker == "" {
		writeError(w, r, &Error{Code: CodeInvalidRequest, Message: "name, type and marker are required"})
		return
	}
	if err := h.m.DeleteRecord(r.Context(), r.PathValue("zone"), req); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) deleteCredentials(w http.ResponseWriter, r *http.Request) {
	d, ok := h.m.(CredentialsDeleter)
	if !ok {
		writeError(w, r, &Error{Code: CodeNotSupported, Message: "this manager does not delete credentials"})
		return
	}
	if err := d.DeleteCredentials(r.Context(), r.PathValue("zone")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) putHosted(w http.ResponseWriter, r *http.Request) {
	var content HostedZone
	if !decodeBody(w, r, maxHostedBytes, &content) {
		return
	}
	out, err := h.m.PutHosted(r.Context(), r.PathValue("zone"), content)
	respond(w, r, out, err)
}

// statusFor maps a protocol error code to its HTTP status.
func statusFor(code string) int {
	switch code {
	case CodeInvalidRequest:
		return http.StatusBadRequest
	case CodeCredentialsRejected:
		return http.StatusUnauthorized
	case CodeNoWritePermission:
		return http.StatusForbidden
	case CodeZoneNotFound, CodeNotSupported:
		return http.StatusNotFound
	case CodeNotOwned:
		return http.StatusConflict
	case CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeRateLimited:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func respond(w http.ResponseWriter, r *http.Request, body any, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	e, ok := asError(err)
	if !ok {
		// The caller only gets a fixed message, so this log line is the one
		// place that keeps the cause.
		slog.Error("manager call failed", "method", r.Method, "path", r.URL.Path, "error", err)
		e = &Error{Code: CodeProviderError, Message: "provider request failed"}
	}
	if e.Code == CodeRateLimited && e.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfterSeconds))
	}
	writeJSON(w, statusFor(e.Code), e)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// decodeBody reads one JSON value of at most limit bytes into v. On failure it
// writes the error response and returns false.
func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, r, &Error{Code: CodeBodyTooLarge, Message: "request body too large"})
			return false
		}
		writeError(w, r, &Error{Code: CodeInvalidRequest, Message: "request body is not valid JSON for this route"})
		return false
	}
	return true
}

// asError reports whether err carries a protocol *Error and returns it.
func asError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
