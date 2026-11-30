package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/owner"
)

// fakeManager is an in-memory managerapi.Manager with the marker semantics of
// the protocol: a record is written with its marker TXT, and a delete is
// refused unless the marker at the provider equals the one sent.
type fakeManager struct {
	mu sync.Mutex

	// down makes every call fail with a transport error.
	down bool
	// checkErr is returned by CheckZone when set.
	checkErr error
	// readErr is returned by Records when set.
	readErr error

	recs   map[string]managerapi.Record // key: zone|name|type (markers use type TXT)
	hosted map[string]managerapi.HostedZone

	checks     int
	puts       int
	deletes    int
	hostedPuts int
}

func newFakeManager() *fakeManager {
	return &fakeManager{
		recs:   map[string]managerapi.Record{},
		hosted: map[string]managerapi.HostedZone{},
	}
}

func fkey(zone, name, t string) string {
	return zone + "|" + strings.ToLower(name) + "|" + t
}

var errTransport = errors.New("connection refused")

func (f *fakeManager) Health(context.Context) (managerapi.HealthResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return managerapi.HealthResponse{}, errTransport
	}
	return managerapi.HealthResponse{Provider: "fake", Version: "test"}, nil
}

func (f *fakeManager) CheckZone(context.Context, string) (managerapi.CheckResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	if f.down {
		return managerapi.CheckResponse{}, errTransport
	}
	if f.checkErr != nil {
		return managerapi.CheckResponse{}, f.checkErr
	}
	return managerapi.CheckResponse{OK: true}, nil
}

func (f *fakeManager) Records(_ context.Context, zone, name, recordType string) (managerapi.RecordsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return managerapi.RecordsResponse{}, errTransport
	}
	if f.readErr != nil {
		return managerapi.RecordsResponse{}, f.readErr
	}
	r, ok := f.recs[fkey(zone, name, recordType)]
	if !ok {
		return managerapi.RecordsResponse{}, nil
	}
	return managerapi.RecordsResponse{Records: []managerapi.Record{r}}, nil
}

func (f *fakeManager) Owned(_ context.Context, zone, cluster string) (managerapi.OwnedResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return managerapi.OwnedResponse{}, errTransport
	}
	var out managerapi.OwnedResponse
	for _, r := range f.recs {
		if r.Type == "TXT" {
			continue
		}
		mk, ok := f.markerFor(zone, r.Name, r.Type)
		if !ok || mk.Cluster != cluster {
			continue
		}
		out.Records = append(out.Records, r)
		out.Markers = append(out.Markers, mk.raw)
	}
	return out, nil
}

// fakeMarker is a parsed marker with its raw value.
type fakeMarker struct {
	owner.Marker
	raw string
}

// markerFor returns the marker that owns name/type in zone, if any.
func (f *fakeManager) markerFor(zone, name, recordType string) (fakeMarker, bool) {
	txt, ok := f.recs[fkey(zone, owner.MarkerName(name), "TXT")]
	if !ok {
		return fakeMarker{}, false
	}
	for _, v := range txt.Values {
		mk, err := owner.Parse(v)
		if err == nil && mk.Type == recordType {
			return fakeMarker{Marker: mk, raw: v}, true
		}
	}
	return fakeMarker{}, false
}

func (f *fakeManager) PutRecord(_ context.Context, zone string, req managerapi.PutRecordRequest) (managerapi.PutRecordResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return managerapi.PutRecordResponse{}, errTransport
	}
	mk, err := owner.Parse(req.Marker)
	if err != nil {
		return managerapi.PutRecordResponse{}, &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: err.Error()}
	}
	f.puts++
	f.recs[fkey(zone, req.Record.Name, req.Record.Type)] = req.Record
	// Merge the marker: replace the value of the same type, keep the others.
	txtKey := fkey(zone, owner.MarkerName(req.Record.Name), "TXT")
	txt := f.recs[txtKey]
	var vals []string
	for _, v := range txt.Values {
		if m, err := owner.Parse(v); err == nil && m.Type == mk.Type {
			continue
		}
		vals = append(vals, v)
	}
	vals = append(vals, req.Marker)
	f.recs[txtKey] = managerapi.Record{Name: owner.MarkerName(req.Record.Name), Type: "TXT", TTL: 300, Values: vals}
	return managerapi.PutRecordResponse{Applied: req.Record}, nil
}

func (f *fakeManager) DeleteRecord(_ context.Context, zone string, req managerapi.DeleteRecordRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errTransport
	}
	mk, ok := f.markerFor(zone, req.Name, req.Type)
	if !ok || mk.raw != req.Marker {
		return &managerapi.Error{Code: managerapi.CodeNotOwned, Message: "marker does not match"}
	}
	f.deletes++
	delete(f.recs, fkey(zone, req.Name, req.Type))
	txtKey := fkey(zone, owner.MarkerName(req.Name), "TXT")
	txt := f.recs[txtKey]
	var vals []string
	for _, v := range txt.Values {
		if v != req.Marker {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		delete(f.recs, txtKey)
	} else {
		txt.Values = vals
		f.recs[txtKey] = txt
	}
	return nil
}

func (f *fakeManager) PutHosted(_ context.Context, zone string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return managerapi.HostedResponse{}, errTransport
	}
	f.hostedPuts++
	f.hosted[zone] = content
	return managerapi.HostedResponse{Serial: content.Serial}, nil
}

// set installs or replaces a record directly, without a marker.
func (f *fakeManager) set(zone, name, recordType string, values ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs[fkey(zone, name, recordType)] = managerapi.Record{Name: name, Type: recordType, TTL: 300, Values: values}
}

// has reports whether a record exists in the fake.
func (f *fakeManager) has(zone, name, recordType string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.recs[fkey(zone, name, recordType)]
	return ok
}

// values returns the values of a record, or nil.
func (f *fakeManager) values(zone, name, recordType string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recs[fkey(zone, name, recordType)].Values
}

// markerOwner returns the server named by the marker of name/type, or "".
func (f *fakeManager) markerOwner(zone, name, recordType string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	mk, ok := f.markerFor(zone, name, recordType)
	if !ok {
		return ""
	}
	return mk.Name
}

func (f *fakeManager) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func (f *fakeManager) counts() (puts, deletes, hostedPuts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts, f.deletes, f.hostedPuts
}

// testClock is a settable clock for the hub.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

// newTestHub builds a hub over a fake controller-runtime client holding objs.
func newTestHub(t *testing.T, clock *testClock, mgrs map[string]managerapi.Manager, objs ...client.Object) (*Hub, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&crd.DNSZone{}, &crd.DNSRecordSet{}).
		Build()
	h, err := New(Options{
		Client:    c,
		Namespace: "gameplane",
		ClusterID: "c1",
		Managers:  mgrs,
		Now:       clock.now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h, c
}

// providerZone returns a Provider DNSZone for apex served by the rfc2136 manager.
func providerZone(name, apex string) *crd.DNSZone {
	return &crd.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: crd.DNSZoneSpec{
			Zone:                 apex,
			Kind:                 crd.ZoneKindProvider,
			Provider:             "rfc2136",
			CredentialsSecretRef: "dns-creds",
			DefaultTTL:           300,
		},
	}
}

// hostedZone returns a Hosted DNSZone for apex.
func hostedZone(name, apex string) *crd.DNSZone {
	return &crd.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: crd.DNSZoneSpec{
			Zone: apex,
			Kind: crd.ZoneKindHosted,
			Hosted: &crd.HostedSpec{
				SOA: crd.SOASpec{
					MName: "ns1." + apex, RName: "hostmaster." + apex,
					Refresh: 3600, Retry: 600, Expire: 1209600, Minimum: 300,
				},
				Nameservers: []string{"ns1.secondary.example.net"},
			},
		},
	}
}

// gameSet returns a GameServer DNSRecordSet in namespace games.
func gameSet(name string, records ...crd.RecordSpec) *crd.DNSRecordSet {
	return &crd.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "games"},
		Spec: crd.DNSRecordSetSpec{
			Owner:   crd.RecordOwner{Kind: crd.OwnerKindGameServer, Name: name},
			Records: records,
		},
	}
}

// adminSet returns an Admin DNSRecordSet in the release namespace.
func adminSet(name, zone string, records ...crd.RecordSpec) *crd.DNSRecordSet {
	return &crd.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "gameplane"},
		Spec: crd.DNSRecordSetSpec{
			Owner:   crd.RecordOwner{Kind: crd.OwnerKindAdmin},
			Zone:    zone,
			Records: records,
		},
	}
}

func aRec(name string, values ...string) crd.RecordSpec {
	return crd.RecordSpec{Name: name, Type: "A", TTL: 300, Values: values}
}

func srvRec(name string, value string) crd.RecordSpec {
	return crd.RecordSpec{Name: name, Type: "SRV", TTL: 300, Values: []string{value}}
}

// statusOf returns the status entry of name/type in a set, or nil.
func statusOf(recs []crd.RecordStatus, name, recordType string) *crd.RecordStatus {
	for i := range recs {
		if recs[i].Name == name && recs[i].Type == recordType {
			return &recs[i]
		}
	}
	return nil
}

// getSet reads a set from the fake client.
func getSet(t *testing.T, c client.Client, ns, name string) *crd.DNSRecordSet {
	t.Helper()
	var rs crd.DNSRecordSet
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &rs); err != nil {
		t.Fatalf("get set %s/%s: %v", ns, name, err)
	}
	return &rs
}

// getZone reads a zone from the fake client.
func getZone(t *testing.T, c client.Client, name string) *crd.DNSZone {
	t.Helper()
	var z crd.DNSZone
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &z); err != nil {
		t.Fatalf("get zone %s: %v", name, err)
	}
	return &z
}

func mustNoErr(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func describe(recs []crd.RecordStatus) string {
	var b strings.Builder
	for _, r := range recs {
		fmt.Fprintf(&b, "[%s %s %s %q] ", r.Name, r.Type, r.State, r.Reason)
	}
	return b.String()
}
