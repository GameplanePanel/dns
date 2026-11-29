package crd

import (
	"encoding/json"
	"strings"
	"testing"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

// zoneYAML is the DNSZone example of contracts/crds.md.
const zoneYAML = `
apiVersion: gameplane.local/v1alpha1
kind: DNSZone
metadata:
  name: example-com
spec:
  zone: example.com
  kind: Hosted
  defaultTTL: 300
  paused: false
  hosted:
    soa: {mname: ns1.example.com, rname: hostmaster.example.com, refresh: 3600, retry: 600, expire: 1209600, minimum: 300}
    nameservers: [ns1.secondary.example.net, ns2.secondary.example.net]
    secondaries:
      - address: 203.0.113.10/32
        tsigSecretRef: dns-tsig-example-com
status:
  state: Connected
  message: ""
  lastSyncTime: "2026-11-27T12:00:00Z"
  ownedRecords: 12
  serial: 2026112703
  journal: []
  conditions: []
`

// recordSetYAML is the DNSRecordSet example of contracts/crds.md.
const recordSetYAML = `
apiVersion: gameplane.local/v1alpha1
kind: DNSRecordSet
metadata:
  name: mc-survival
  namespace: games
  ownerReferences: [{kind: GameServer, name: mc-survival, controller: true}]
  finalizers: [gameplane.local/dns-withdraw]
spec:
  owner: {kind: GameServer, name: mc-survival}
  records:
    - {name: play.example.com, type: A, ttl: 300, values: ["198.51.100.7"]}
    - {name: _minecraft._tcp.play.example.com, type: SRV, ttl: 300, values: ["0 0 31234 play.example.com."]}
status:
  observedGeneration: 3
  records:
    - {name: play.example.com, type: A, zone: example.com, state: Published, reason: "", appliedValues: ["198.51.100.7"], lastAppliedTime: "2026-11-27T12:00:00Z"}
`

func TestSchemeRegistersDNSKinds(t *testing.T) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	for _, kind := range []string{"DNSZone", "DNSZoneList", "DNSRecordSet", "DNSRecordSetList"} {
		obj, err := s.New(GroupVersion.WithKind(kind))
		if err != nil {
			t.Fatalf("New(%s): %v", kind, err)
		}
		if _, ok := obj.(runtime.Object); !ok {
			t.Fatalf("%s is not a runtime.Object", kind)
		}
	}
	if !s.Recognizes(GroupVersion.WithKind("DNSZone")) {
		t.Fatal("scheme does not recognise DNSZone")
	}
}

func TestZoneYAMLRoundTrip(t *testing.T) {
	var z DNSZone
	if err := yaml.Unmarshal([]byte(zoneYAML), &z); err != nil {
		t.Fatalf("unmarshal zone example: %v", err)
	}
	if z.Name != "example-com" || z.Spec.Zone != "example.com" || z.Spec.Kind != ZoneKindHosted {
		t.Fatalf("zone identity wrong: %+v", z.ObjectMeta)
	}
	if z.Spec.Hosted == nil || z.Spec.Hosted.SOA.Minimum != 300 || len(z.Spec.Hosted.Secondaries) != 1 {
		t.Fatalf("hosted spec wrong: %+v", z.Spec.Hosted)
	}
	if z.Status.Serial != 2026112703 || z.Status.OwnedRecords != 12 || z.Status.LastSyncTime == nil {
		t.Fatalf("zone status wrong: %+v", z.Status)
	}

	data, err := json.Marshal(&z)
	if err != nil {
		t.Fatalf("marshal zone: %v", err)
	}
	var back DNSZone
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal zone JSON: %v", err)
	}
	if !apiequality.Semantic.DeepEqual(z, back) {
		t.Fatalf("zone changed across JSON round trip:\n%+v\n%+v", z, back)
	}
}

func TestRecordSetYAMLRoundTrip(t *testing.T) {
	var rs DNSRecordSet
	if err := yaml.Unmarshal([]byte(recordSetYAML), &rs); err != nil {
		t.Fatalf("unmarshal record set example: %v", err)
	}
	if rs.Spec.Owner.Kind != OwnerKindGameServer || len(rs.Spec.Records) != 2 {
		t.Fatalf("record set spec wrong: %+v", rs.Spec)
	}
	if rs.Spec.Records[1].Type != "SRV" || rs.Spec.Records[1].Values[0] != "0 0 31234 play.example.com." {
		t.Fatalf("SRV record wrong: %+v", rs.Spec.Records[1])
	}
	if rs.Status.Records[0].State != RecordStatePublished || rs.Status.ObservedGeneration != 3 {
		t.Fatalf("record set status wrong: %+v", rs.Status)
	}
	if len(rs.Finalizers) != 1 || rs.Finalizers[0] != WithdrawFinalizer {
		t.Fatalf("finalizers wrong: %v", rs.Finalizers)
	}

	data, err := json.Marshal(&rs)
	if err != nil {
		t.Fatalf("marshal record set: %v", err)
	}
	var back DNSRecordSet
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal record set JSON: %v", err)
	}
	if !apiequality.Semantic.DeepEqual(rs, back) {
		t.Fatalf("record set changed across JSON round trip:\n%+v\n%+v", rs, back)
	}
}

func TestZoneDeepCopyIsIndependent(t *testing.T) {
	var z DNSZone
	if err := yaml.Unmarshal([]byte(zoneYAML), &z); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	z.Status.Journal = []JournalEntry{{
		Serial: 1,
		Added:  []RecordSpec{{Name: "a.example.com", Type: "A", Values: []string{"192.0.2.1"}}},
	}}
	z.Status.Conditions = []metav1.Condition{{Type: "Ready", Reason: "Old"}}

	cp := z.DeepCopy()
	cp.Spec.Hosted.Nameservers[0] = "changed"
	cp.Spec.Hosted.Secondaries[0].Address = "changed"
	cp.Status.Journal[0].Added[0].Values[0] = "changed"
	cp.Status.Conditions[0].Reason = "New"
	*cp.Status.LastSyncTime = metav1.Time{}
	cp.Labels = map[string]string{"x": "y"}

	if z.Spec.Hosted.Nameservers[0] != "ns1.secondary.example.net" ||
		z.Spec.Hosted.Secondaries[0].Address != "203.0.113.10/32" ||
		z.Status.Journal[0].Added[0].Values[0] != "192.0.2.1" ||
		z.Status.Conditions[0].Reason != "Old" ||
		z.Status.LastSyncTime.IsZero() ||
		z.Labels != nil {
		t.Fatal("mutating the copy changed the original")
	}

	obj := z.DeepCopyObject()
	if _, ok := obj.(*DNSZone); !ok {
		t.Fatalf("DeepCopyObject returned %T", obj)
	}
}

func TestRecordSetDeepCopyIsIndependent(t *testing.T) {
	var rs DNSRecordSet
	if err := yaml.Unmarshal([]byte(recordSetYAML), &rs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	list := &DNSRecordSetList{Items: []DNSRecordSet{rs}}
	cp := list.DeepCopy()
	cp.Items[0].Spec.Records[0].Values[0] = "changed"
	cp.Items[0].Status.Records[0].AppliedValues[0] = "changed"
	cp.Items[0].Status.Records[0].State = RecordStateNotPublished

	if rs.Spec.Records[0].Values[0] != "198.51.100.7" ||
		rs.Status.Records[0].AppliedValues[0] != "198.51.100.7" ||
		rs.Status.Records[0].State != RecordStatePublished {
		t.Fatal("mutating the list copy changed the original")
	}
	if _, ok := list.DeepCopyObject().(*DNSRecordSetList); !ok {
		t.Fatal("DeepCopyObject of list has wrong type")
	}
}

// TestJournalMatchesOperatorShape pins the journal wire shape to the operator
// CRD (DNSZoneJournalEntry): serial is an int64 and changes are added/removed
// record lists. A different shape would be pruned by the API server.
func TestJournalMatchesOperatorShape(t *testing.T) {
	const statusYAML = `
serial: 9999999999
journal:
  - serial: 9999999999
    added: [{name: a.example.com, type: A, ttl: 300, values: ["192.0.2.1"]}]
    removed: [{name: b.example.com, type: A, ttl: 300, values: ["192.0.2.2"]}]
`
	var st DNSZoneStatus
	if err := yaml.Unmarshal([]byte(statusYAML), &st); err != nil {
		t.Fatalf("unmarshal journal status: %v", err)
	}
	if st.Serial != 9999999999 || len(st.Journal) != 1 {
		t.Fatalf("status wrong: %+v", st)
	}
	e := st.Journal[0]
	if e.Serial != 9999999999 || len(e.Added) != 1 || len(e.Removed) != 1 ||
		e.Added[0].Name != "a.example.com" || e.Removed[0].Values[0] != "192.0.2.2" {
		t.Fatalf("journal entry wrong: %+v", e)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"serial":9999999999`, `"added":`, `"removed":`} {
		if !strings.Contains(string(data), key) {
			t.Fatalf("marshalled journal lacks %s: %s", key, data)
		}
	}
	if strings.Contains(string(data), `"changes"`) || strings.Contains(string(data), `"time"`) {
		t.Fatalf("journal still carries the old shape: %s", data)
	}
}
