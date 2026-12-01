package hub

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

const testCredNS = "gameplane-dns"

// newCredHub is newTestHub with Secrets in the scheme and the credentials
// namespace set to credNS ("" turns the cleanup off).
func newCredHub(t *testing.T, credNS string, mgrs map[string]managerapi.Manager, objs ...client.Object) (*Hub, client.Client) {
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
		Client:               c,
		Namespace:            "gameplane",
		CredentialsNamespace: credNS,
		ClusterID:            "c1",
		Managers:             mgrs,
		Now:                  clock.now,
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
	z.Annotations = map[string]string{DeleteCredentialsAnnotation: "true"}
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

func TestZoneDeleteRemovesAnnotatedCredentials(t *testing.T) {
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	h, c := newCredHub(t, testCredNS, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
	removeZone(t, h, c)
	if fm.has(testZone, "play.example.com", "A") {
		t.Fatal("owned record remains after zone delete")
	}
	if secretExists(t, c) {
		t.Fatal("credentials Secret remains after an annotated zone was removed")
	}
}

func TestZoneDeleteKeepsCredentialsWithoutAnnotation(t *testing.T) {
	fm := newFakeManager()
	h, c := newCredHub(t, testCredNS, map[string]managerapi.Manager{"rfc2136": fm}, providerZone("example-com", testZone), credSecret())
	removeZone(t, h, c)
	if !secretExists(t, c) {
		t.Fatal("credentials Secret of a zone without the annotation was deleted")
	}
}

func TestPausedZoneDeleteKeepsRecordsAndRemovesCredentials(t *testing.T) {
	fm := newFakeManager()
	seedOwned(t, fm, "c1", "games", "mc", testZone, "play.example.com", "A", "203.0.113.7")
	zone := annotatedZone()
	zone.Spec.Paused = true
	h, c := newCredHub(t, testCredNS, map[string]managerapi.Manager{"rfc2136": fm}, zone, credSecret())
	removeZone(t, h, c)
	if !fm.has(testZone, "play.example.com", "A") {
		t.Fatal("paused zone deletion removed records")
	}
	if secretExists(t, c) {
		t.Fatal("credentials Secret remains after a paused annotated zone was removed")
	}
}

func TestZoneDeleteKeepsCredentialsWhenCleanupIsOff(t *testing.T) {
	fm := newFakeManager()
	h, c := newCredHub(t, "", map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone(), credSecret())
	removeZone(t, h, c)
	if !secretExists(t, c) {
		t.Fatal("credentials Secret was deleted with no credentials namespace configured")
	}
}

func TestZoneDeleteWithCredentialsAlreadyGone(t *testing.T) {
	fm := newFakeManager()
	h, c := newCredHub(t, testCredNS, map[string]managerapi.Manager{"rfc2136": fm}, annotatedZone())
	removeZone(t, h, c)
}
