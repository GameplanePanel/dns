package managerapi

import (
	"context"
	"fmt"
	"slices"
)

// Error codes of the protocol. The hub maps them to DNSZone.status.state and to
// DNSRecordSet record reasons.
const (
	CodeCredentialsRejected = "credentials_rejected"
	CodeZoneNotFound        = "zone_not_found"
	CodeNoWritePermission   = "no_write_permission"
	CodeRateLimited         = "rate_limited"
	CodeNotOwned            = "not_owned"
	CodeProviderError       = "provider_error"

	// CodeInvalidRequest and CodeBodyTooLarge are produced by the handler for
	// malformed or oversized requests. They are not in the provider error set.
	CodeInvalidRequest = "invalid_request"
	CodeBodyTooLarge   = "body_too_large"

	// CodeNotSupported is produced by the handler when the served Manager does
	// not implement an optional call (for example CredentialsDeleter).
	CodeNotSupported = "not_supported"
)

// Error is the JSON error body of every failed call. It implements error, so
// the client returns it as *Error and callers use errors.As to read the code.
type Error struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
}

// Error implements error.
func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("managerapi: %s", e.Code)
	}
	return fmt.Sprintf("managerapi: %s: %s", e.Code, e.Message)
}

// Manager is the provider-side contract. Each implementation serves one
// provider type and every zone of that type in its cluster; it loads the
// zone's credentials itself and never returns them.
type Manager interface {
	// Health reports the provider type and the manager version.
	Health(ctx context.Context) (HealthResponse, error)
	// CheckZone runs the write test for zone (create then delete a TXT record).
	CheckZone(ctx context.Context, zone string) (CheckResponse, error)
	// Records returns the current records of one name and type, owned or not.
	Records(ctx context.Context, zone, name, recordType string) (RecordsResponse, error)
	// Owned returns the records whose ownership marker names cluster.
	Owned(ctx context.Context, zone, cluster string) (OwnedResponse, error)
	// PutRecord creates or replaces one name and type together with its marker.
	PutRecord(ctx context.Context, zone string, req PutRecordRequest) (PutRecordResponse, error)
	// DeleteRecord removes one name and type when the marker at the provider
	// equals req.Marker.
	DeleteRecord(ctx context.Context, zone string, req DeleteRecordRequest) error
	// PutHosted replaces the full content of a hosted zone.
	PutHosted(ctx context.Context, zone string, content HostedZone) (HostedResponse, error)
}

// CredentialsDeleter is implemented by managers that can delete the
// Gameplane-created credentials Secret of a removed zone. It is optional, so
// it is not part of Manager: the handler answers not_supported when the served
// Manager does not implement it. The hub never touches Secrets itself (FR-012).
type CredentialsDeleter interface {
	// DeleteCredentials deletes the credentials Secret of zone once the zone
	// is being removed and allows it. A Secret that is already gone, or that
	// the zone does not allow to delete, is not an error.
	DeleteCredentials(ctx context.Context, zone string) error
}

// ProviderZone is the manager key of the hidden-primary zone manager, which
// serves Hosted zones.
const ProviderZone = "zone"

// providerTypes are the manager keys of spec 046: the provider managers and
// the zone manager.
var providerTypes = []string{"cloudflare", "ovh", "hetzner", "rfc2136", ProviderZone}

// IsProviderType reports whether name is a manager key of spec 046.
func IsProviderType(name string) bool {
	return slices.Contains(providerTypes, name)
}
