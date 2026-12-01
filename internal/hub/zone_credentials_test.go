package hub

import (
	"context"
	"errors"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const testCredNS = "gameplane-dns"

// credManager is a fakeManager that also implements
// managerapi.CredentialsDeleter and records every DeleteCredentials call.
type credManager struct {
	*fakeManager

	credMu   sync.Mutex
	credErr  error
	credCall []string
}

func newCredManager() *credManager {
	return &credManager{fakeManager: newFakeManager()}
}

func (m *credManager) DeleteCredentials(_ context.Context, zone string) error {
	m.credMu.Lock()
	defer m.credMu.Unlock()
	m.credCall = append(m.credCall, zone)
	return m.credErr
}

func (m *credManager) calls() []string {
	m.credMu.Lock()
	defer m.credMu.Unlock()
	return append([]string(nil), m.credCall...)
}

var _ managerapi.CredentialsDeleter = (*credManager)(nil)

// newCredHub is newTestHub with Secrets in the scheme, so the tests can check
// that the hub itself never deletes a Secret (FR-012).
func newCredHub(t *testing.T, mgrs map[string]managerapi.Manager, objs ...client.Object) (*Hub, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("core scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&crd.DNSZone{}, &crd.DNSRecordSet{}).
		Build()
	clock := &testClock{t: base}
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

func credSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testCredNS, Name: "dns-creds"}}
}

func annotatedZone() *crd.DNSZone {
	z := providerZone("example-com", testZone)
	z.Annotations = map[string]string{crd.DeleteCredentialsAnnotation: "true"}
	return z
}

// removeZone reconciles the zone once (adds the finalizer), deletes it and
// reconciles again (runs the finalizer), failing the test on any error.
func removeZone(t *testing.T, h *Hub, c client.Client) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	mustNoErr(t, c.Delete(ctx, getZone(t, c, "example-com")), "delete zone")
	if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	var z crd.DNSZone
	if err := c.Get(ctx, client.ObjectKey{Name: "example-com"}, &z); !apierrors.IsNotFound(err) {
		t.Fatalf("zone still exists after finalize: %v", err)
	}
}

func secretExists(t *testing.T, c client.Client) bool {
	t.Helper()
	var s corev1.Secret
	err := c.Get(context.Background(), client.ObjectKey{Namespace: testCredNS, Name: "dns-creds"}, &s)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get secret: %v", err)
	}
	return err == nil
}

func wantCredCalls(t *testing.T, m *credManager, want ...string) {
	t.Helper()
	got := m.calls()
	if len(got) != len(want) {
		t.Fatalf("DeleteCredentials calls = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DeleteCredentials calls = %q, want %q", got, want)
		}
	}
}

func TestZoneDeleteRemovesAnnotatedCredentials(t *testing.T) {
	fm := newCredManager()
	seedOwned(t, fm.fakeManager, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
	removeZone(t, h, c)
	if fm.has(testZone, "play.example.com", "A") {
		t.Fatal("owned record remains after zone delete")
	}
	wantCredCalls(t, fm, testZone)
	if !secretExists(t, c) {
		t.Fatal("the hub deleted the credentials Secret itself; only the manager may (FR-012)")
	}
}

func TestZoneDeleteKeepsCredentialsWithoutAnnotation(t *testing.T) {
	fm := newCredManager()
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), credSecret())
	removeZone(t, h, c)
	wantCredCalls(t, fm)
	if !secretExists(t, c) {
		t.Fatal("credentials Secret of a zone without the annotation was deleted")
	}
}

func TestPausedZoneDeleteKeepsRecordsAndRemovesCredentials(t *testing.T) {
	fm := newCredManager()
	seedOwned(t, fm.fakeManager, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	zone := annotatedZone()
	zone.Spec.Paused = true
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, zone, credSecret())
	removeZone(t, h, c)
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("paused zone deletion removed records")
	}
	wantCredCalls(t, fm, testZone)
}

func TestZoneDeleteWithManagerWithoutCredentialsDeleter(t *testing.T) {
	fm := newFakeManager()
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
	removeZone(t, h, c)
	if !secretExists(t, c) {
		t.Fatal("credentials Secret was deleted although the manager cannot delete credentials")
	}
}

func TestZoneDeleteWithCredentialsAlreadyGone(t *testing.T) {
	fm := newCredManager()
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone())
	removeZone(t, h, c)
	wantCredCalls(t, fm, testZone)
}

func TestZoneDeleteSkipsCredentialsWithoutSecretRef(t *testing.T) {
	fm := newCredManager()
	zone := annotatedZone()
	zone.Spec.CredentialsSecretRef = ""
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, zone)
	removeZone(t, h, c)
	wantCredCalls(t, fm)
}

func TestHostedZoneDeleteNeverDeletesCredentials(t *testing.T) {
	zm := newCredManager()
	zone := hostedZone("example-com", testZone)
	zone.Annotations = map[string]string{crd.DeleteCredentialsAnnotation: "true"}
	zone.Spec.CredentialsSecretRef = "dns-creds"
	h, c := newCredHub(t, map[string]managerapi.Manager{"zone": zm}, zone)
	removeZone(t, h, c)
	wantCredCalls(t, zm)
}

func TestZoneDeleteIgnoresNotSupported(t *testing.T) {
	fm := newCredManager()
	fm.credErr = &managerapi.Error{Code: managerapi.CodeNotSupported, Message: "older manager"}
	h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
	removeZone(t, h, c)
	wantCredCalls(t, fm, testZone)
}

func TestZoneDeleteKeepsFinalizerWhenCredentialsDeleteFails(t *testing.T) {
	for name, credErr := range map[string]error{
		"provider error": &managerapi.Error{Code: managerapi.CodeProviderError, Message: "boom"},
		"invalid":        &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "zone is not being removed"},
		"transport":      errors.New("connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			fm := newCredManager()
			fm.credErr = credErr
			h, c := newCredHub(t, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
			ctx := context.Background()
			if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			mustNoErr(t, c.Delete(ctx, getZone(t, c, "example-com")), "delete zone")
			_, err := h.ReconcileZone(ctx, "example-com")
			if !errors.Is(err, credErr) {
				t.Fatalf("finalize error = %v, want it to wrap %v", err, credErr)
			}
			z := getZone(t, c, "example-com")
			if !controllerutil.ContainsFinalizer(z, ZoneFinalizer) {
				t.Fatal("zone finalizer removed although the credentials delete failed")
			}

			fm.credMu.Lock()
			fm.credErr = nil
			fm.credMu.Unlock()
			if _, err := h.ReconcileZone(ctx, "example-com"); err != nil {
				t.Fatalf("retry finalize: %v", err)
			}
			var gone crd.DNSZone
			if err := c.Get(ctx, client.ObjectKey{Name: "example-com"}, &gone); !apierrors.IsNotFound(err) {
				t.Fatalf("zone still exists after a successful retry: %v", err)
			}
			wantCredCalls(t, fm, testZone, testZone)
		})
	}
}
