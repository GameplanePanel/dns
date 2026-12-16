// Package crd holds the minimal Go types of the Gameplane DNS custom resources
// (spec 046, contracts/crds.md and data-model.md) that the hub reads and
// writes. The canonical CRD definitions live in the Gameplane operator; these
// types mirror them field for field and must change in step with them.
package crd

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Zone kinds (DNSZone.spec.kind).
const (
	ZoneKindProvider = "Provider"
	ZoneKindHosted   = "Hosted"
)

// DNSZone states (DNSZone.status.state).
const (
	Connected           = "Connected"
	ManagerUnreachable  = "ManagerUnreachable"
	CredentialsRejected = "CredentialsRejected"
	ZoneNotFound        = "ZoneNotFound"
	NoWritePermission   = "NoWritePermission"
	Pending             = "Pending"
)

// DNSRecordSet record states (DNSRecordSet.status.records[].state).
const (
	RecordStatePublished    = "Published"
	RecordStatePresent      = "Present"
	RecordStatePending      = "Pending"
	RecordStateNotPublished = "NotPublished"
)

// Owner kinds (DNSRecordSet.spec.owner.kind).
const (
	OwnerKindGameServer = "GameServer"
	OwnerKindAdmin      = "Admin"
)

// DeleteCredentialsAnnotation marks a DNSZone whose credentials Secret was
// created by Gameplane for that zone alone. When such a zone is removed, the
// hub asks the zone's provider manager to delete the Secret after the zone's
// records are withdrawn, so a later reconnect under the same name starts
// clean. Zones without it (for example GitOps zones that reference an existing
// Secret) never lose their Secret.
const DeleteCredentialsAnnotation = "gameplane.local/dns-delete-credentials"

// TestAnnotation is the DNSZone annotation that, when changed, makes the hub
// run the zone's write test again (contracts/crds.md). The provider managers
// also load the zone's credentials again when it changes.
const TestAnnotation = "gameplane.local/dns-test"

// WithdrawFinalizer is added by the hub to every DNSRecordSet so that its
// records are withdrawn before the object disappears (FR-005).
const WithdrawFinalizer = "gameplane.local/dns-withdraw"

// DNSZone is one zone Gameplane may publish into. It is cluster-scoped.
type DNSZone struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DNSZoneSpec   `json:"spec,omitempty"`
	Status DNSZoneStatus `json:"status,omitempty"`
}

// DNSZoneSpec is the desired zone configuration.
type DNSZoneSpec struct {
	Zone                 string      `json:"zone"`
	Kind                 string      `json:"kind"`
	Provider             string      `json:"provider,omitempty"`
	CredentialsSecretRef string      `json:"credentialsSecretRef,omitempty"`
	DefaultTTL           int32       `json:"defaultTTL,omitempty"`
	Paused               bool        `json:"paused,omitempty"`
	Hosted               *HostedSpec `json:"hosted,omitempty"`
}

// HostedSpec configures a hosted (hidden primary) zone.
type HostedSpec struct {
	SOA         SOASpec         `json:"soa"`
	Nameservers []string        `json:"nameservers,omitempty"`
	Secondaries []SecondarySpec `json:"secondaries,omitempty"`
}

// SOASpec is the SOA data of a hosted zone.
type SOASpec struct {
	MName   string `json:"mname"`
	RName   string `json:"rname"`
	Refresh int32  `json:"refresh"`
	Retry   int32  `json:"retry"`
	Expire  int32  `json:"expire"`
	Minimum int32  `json:"minimum"`
}

// SecondarySpec is one allowed secondary of a hosted zone.
type SecondarySpec struct {
	Address       string `json:"address"`
	TSIGSecretRef string `json:"tsigSecretRef"`
}

// DNSZoneStatus is what the hub observed for the zone.
type DNSZoneStatus struct {
	State        string             `json:"state,omitempty"`
	Message      string             `json:"message,omitempty"`
	LastSyncTime *metav1.Time       `json:"lastSyncTime,omitempty"`
	OwnedRecords int32              `json:"ownedRecords,omitempty"`
	Serial       int64              `json:"serial,omitempty"`
	Journal      []JournalEntry     `json:"journal,omitempty"`
	Conditions   []metav1.Condition `json:"conditions,omitempty"`
}

// JournalEntry records the record changes applied at one serial of a hosted
// zone, kept for IXFR (the last 20 serials are retained). Mirrors
// DNSZoneJournalEntry in the operator CRD.
type JournalEntry struct {
	// Serial is the zone serial this change produced.
	Serial int64 `json:"serial"`
	// Added lists the records added at this serial.
	Added []RecordSpec `json:"added,omitempty"`
	// Removed lists the records removed at this serial.
	Removed []RecordSpec `json:"removed,omitempty"`
}

// DNSZoneList is a list of DNSZone.
type DNSZoneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []DNSZone `json:"items"`
}

// DNSRecordSet is the desired records of one owner and what happened to them.
// It is namespaced.
type DNSRecordSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DNSRecordSetSpec   `json:"spec,omitempty"`
	Status DNSRecordSetStatus `json:"status,omitempty"`
}

// DNSRecordSetSpec is the desired record set.
type DNSRecordSetSpec struct {
	Owner   RecordOwner  `json:"owner"`
	Zone    string       `json:"zone,omitempty"`
	Records []RecordSpec `json:"records"`
}

// RecordOwner names the owner of a record set: a GameServer or the admin.
type RecordOwner struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// RecordSpec is one desired record (one name and type).
type RecordSpec struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	TTL    int32    `json:"ttl"`
	Values []string `json:"values"`
}

// DNSRecordSetStatus is the observed state of a record set.
type DNSRecordSetStatus struct {
	ObservedGeneration int64          `json:"observedGeneration,omitempty"`
	Records            []RecordStatus `json:"records,omitempty"`
}

// RecordStatus is the outcome for one desired record.
type RecordStatus struct {
	Name            string       `json:"name"`
	Type            string       `json:"type"`
	Zone            string       `json:"zone,omitempty"`
	State           string       `json:"state"`
	Reason          string       `json:"reason,omitempty"`
	AppliedValues   []string     `json:"appliedValues,omitempty"`
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`
}

// DNSRecordSetList is a list of DNSRecordSet.
type DNSRecordSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []DNSRecordSet `json:"items"`
}
