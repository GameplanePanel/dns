// Package managerapi defines the hub to manager protocol of Gameplane spec 046
// (contracts/manager-api.md): the wire types, the Manager interface that every
// manager implements, the mTLS configurations of both sides, and the HTTP
// handler that serves a Manager. The hub's client is internal/managerclient.
package managerapi

// Record is one DNS record set (one name and type) on the wire. The name is an
// FQDN without a trailing dot. SRV values have the form "priority weight port
// target." and A/AAAA values are plain addresses.
type Record struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	TTL    int      `json:"ttl"`
	Values []string `json:"values"`
}

// HealthResponse is returned by GET /v1/health.
type HealthResponse struct {
	Provider string `json:"provider"`
	Version  string `json:"version"`
	// Instance changes every time the manager process starts. The hub uses
	// it to notice a restart that happened between two health checks.
	Instance string `json:"instance,omitempty"`
}

// CheckResponse is returned by POST /v1/zones/{zone}/check.
type CheckResponse struct {
	OK bool `json:"ok"`
}

// RecordsResponse is returned by GET /v1/zones/{zone}/records.
type RecordsResponse struct {
	Records []Record `json:"records"`
}

// OwnedResponse is returned by GET /v1/zones/{zone}/owned. Markers holds the
// raw ownership marker values found at the marker names of the owned records.
type OwnedResponse struct {
	Records []Record `json:"records"`
	Markers []string `json:"markers"`
}

// PutRecordRequest is the body of PUT /v1/zones/{zone}/records. Marker is the
// serialized ownership marker (see internal/owner) written alongside the record.
type PutRecordRequest struct {
	Record Record `json:"record"`
	Marker string `json:"marker"`
}

// PutRecordResponse is returned by PUT /v1/zones/{zone}/records.
type PutRecordResponse struct {
	Applied Record `json:"applied"`
}

// DeleteRecordRequest is the body of DELETE /v1/zones/{zone}/records. The
// manager removes the record only while the marker at the provider equals Marker.
type DeleteRecordRequest struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Marker string `json:"marker"`
}

// SOA is the start of authority data of a hosted zone.
type SOA struct {
	MName   string `json:"mname"`
	RName   string `json:"rname"`
	Refresh uint32 `json:"refresh"`
	Retry   uint32 `json:"retry"`
	Expire  uint32 `json:"expire"`
	Minimum uint32 `json:"minimum"`
}

// JournalEntry is one change of a hosted zone: the records that the change
// added and removed, and the serial it produced. The zone manager serves IXFR
// from these entries.
type JournalEntry struct {
	Serial  uint32   `json:"serial"`
	Added   []Record `json:"added,omitempty"`
	Removed []Record `json:"removed,omitempty"`
}

// HostedZone is the full content of a hosted zone, sent by the hub as the body
// of PUT /v1/hosted/{zone}. The manager swaps it in atomically and sends NOTIFY.
// Journal holds the last changes that led to Serial (oldest first, at most 20);
// it is empty when the hub cannot vouch for an unbroken chain, and transfers
// then fall back to AXFR.
type HostedZone struct {
	Serial  uint32         `json:"serial"`
	SOA     SOA            `json:"soa"`
	NS      []string       `json:"ns"`
	Records []Record       `json:"records"`
	Journal []JournalEntry `json:"journal,omitempty"`
}

// HostedResponse is returned by PUT /v1/hosted/{zone}.
type HostedResponse struct {
	Serial uint32 `json:"serial"`
}
