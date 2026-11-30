package hub

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// errFault is the failure injected by faultClient and flakyZoneManager.
var errFault = errors.New("injected failure")

// faultClient wraps a controller-runtime client and fails the calls selected
// by its fields. Unset fields pass every call through to the wrapped client.
type faultClient struct {
	client.Client

	getSetErr     error // Get of a DNSRecordSet
	getZoneErr    error // Get of a DNSZone
	listZoneErr   error // List of DNSZones
	listSetErr    error // List of DNSRecordSets
	patchSetErr   error // metadata Patch of a DNSRecordSet (finalizers)
	statusSetErr  error // status Patch of a DNSRecordSet
	statusZoneErr error // status Patch of a DNSZone
}

// resetFaults clears every injected failure.
func resetFaults(f *faultClient) {
	*f = faultClient{Client: f.Client}
}

func (f *faultClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *crd.DNSRecordSet:
		if f.getSetErr != nil {
			return f.getSetErr
		}
	case *crd.DNSZone:
		if f.getZoneErr != nil {
			return f.getZoneErr
		}
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

func (f *faultClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch list.(type) {
	case *crd.DNSZoneList:
		if f.listZoneErr != nil {
			return f.listZoneErr
		}
	case *crd.DNSRecordSetList:
		if f.listSetErr != nil {
			return f.listSetErr
		}
	}
	return f.Client.List(ctx, list, opts...)
}

func (f *faultClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*crd.DNSRecordSet); ok && f.patchSetErr != nil {
		return f.patchSetErr
	}
	return f.Client.Patch(ctx, obj, patch, opts...)
}

// Status returns a status writer whose Patch can be made to fail.
func (f *faultClient) Status() client.SubResourceWriter {
	return &faultStatusWriter{SubResourceWriter: f.Client.Status(), faults: f}
}

type faultStatusWriter struct {
	client.SubResourceWriter
	faults *faultClient
}

func (w *faultStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	switch obj.(type) {
	case *crd.DNSRecordSet:
		if w.faults.statusSetErr != nil {
			return w.faults.statusSetErr
		}
	case *crd.DNSZone:
		if w.faults.statusZoneErr != nil {
			return w.faults.statusZoneErr
		}
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// flakyZoneManager is a fake manager whose hosted-zone writes can be made to
// fail, or to report a serial other than the one sent. Everything else behaves
// as in fakeManager.
type flakyZoneManager struct {
	*fakeManager
	putHostedErr error
	serialSkew   uint32
}

func (f *flakyZoneManager) PutHosted(ctx context.Context, zone string, content managerapi.HostedZone) (managerapi.HostedResponse, error) {
	if f.putHostedErr != nil {
		return managerapi.HostedResponse{}, f.putHostedErr
	}
	resp, err := f.fakeManager.PutHosted(ctx, zone, content)
	if err != nil {
		return resp, err
	}
	resp.Serial += f.serialSkew
	return resp, nil
}

// newFaultHub is newTestHub with the client wrapped in a faultClient. It
// returns the hub, the wrapper (to inject faults) and the raw fake client (to
// seed and read objects without faults).
func newFaultHub(t *testing.T, clock *testClock, mgrs map[string]managerapi.Manager, objs ...client.Object) (*Hub, *faultClient, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	raw := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&crd.DNSZone{}, &crd.DNSRecordSet{}).
		Build()
	fc := &faultClient{Client: raw}
	h, err := New(Options{
		Client:    fc,
		Namespace: "gameplane",
		ClusterID: "c1",
		Managers:  mgrs,
		Now:       clock.now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h, fc, raw
}
