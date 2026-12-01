package providers

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const credTestUID = types.UID("secret-uid-1")

// credFixture holds a fake cluster and records every Secret delete.
type credFixture struct {
	c       client.Client
	deletes []client.DeleteOptions
	delErr  error
	getErr  error
}

func newCredFixture(t *testing.T, objs ...client.Object) *credFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatalf("crd scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("core scheme: %v", err)
	}
	f := &credFixture{}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	f.c = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && f.getErr != nil {
				return f.getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			f.deletes = append(f.deletes, o)
			if f.delErr != nil {
				return f.delErr
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	return f
}

func (f *credFixture) zones() *Zones {
	return &Zones{
		Zones:        f.c,
		Secrets:      f.c,
		SecretWriter: f.c,
		Namespace:    zonesTestNamespace,
		Provider:     "rfc2136",
		Build:        unusedBuild,
	}
}

func (f *credFixture) secretExists(t *testing.T) bool {
	t.Helper()
	var s corev1.Secret
	err := f.c.Get(context.Background(), client.ObjectKey{Namespace: zonesTestNamespace, Name: "creds"}, &s)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get secret: %v", err)
	}
	return err == nil
}

// removingZone is an annotated rfc2136 zone that is being deleted.
func removingZone() *crd.DNSZone {
	z := providerZone("example.com", "example.com", crd.ZoneKindProvider, "rfc2136", "creds")
	now := metav1.Now()
	z.DeletionTimestamp = &now
	z.Finalizers = []string{"gameplane.local/dns-zone"}
	z.Annotations = map[string]string{crd.DeleteCredentialsAnnotation: "true"}
	return z
}

func labelledSecret() *corev1.Secret {
	s := credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"})
	s.UID = credTestUID
	return s
}

func TestDeleteCredentialsDeletesWithUIDPrecondition(t *testing.T) {
	f := newCredFixture(t, removingZone(), labelledSecret())
	if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if len(f.deletes) != 1 {
		t.Fatalf("deletes = %d, want 1", len(f.deletes))
	}
	pre := f.deletes[0].Preconditions
	if pre == nil || pre.UID == nil || *pre.UID != credTestUID {
		t.Fatalf("delete preconditions = %+v, want UID %s", pre, credTestUID)
	}
	if f.secretExists(t) {
		t.Fatal("credentials Secret remains")
	}
}

func TestDeleteCredentialsRefusesZoneNotBeingRemoved(t *testing.T) {
	z := removingZone()
	z.DeletionTimestamp = nil
	z.Finalizers = nil
	f := newCredFixture(t, z, labelledSecret())
	err := f.zones().DeleteCredentials(context.Background(), "example.com")
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeInvalidRequest {
		t.Fatalf("DeleteCredentials error = %v, want invalid_request", err)
	}
	if len(f.deletes) != 0 || !f.secretExists(t) {
		t.Fatal("Secret of a zone that is not being removed was deleted")
	}
}

func TestDeleteCredentialsKeepsSecretWhenZoneDoesNotAllowIt(t *testing.T) {
	cases := map[string]func(*crd.DNSZone){
		"no annotation":    func(z *crd.DNSZone) { z.Annotations = nil },
		"annotation false": func(z *crd.DNSZone) { z.Annotations[crd.DeleteCredentialsAnnotation] = "false" },
		"hosted kind":      func(z *crd.DNSZone) { z.Spec.Kind = crd.ZoneKindHosted },
		"other provider":   func(z *crd.DNSZone) { z.Spec.Provider = "cloudflare" },
		"no secret ref":    func(z *crd.DNSZone) { z.Spec.CredentialsSecretRef = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			z := removingZone()
			mutate(z)
			f := newCredFixture(t, z, labelledSecret())
			if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
				t.Fatalf("DeleteCredentials: %v", err)
			}
			if len(f.deletes) != 0 || !f.secretExists(t) {
				t.Fatal("Secret was deleted")
			}
		})
	}
}

func TestDeleteCredentialsRefusesSecretWithoutProviderLabel(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no label":    nil,
		"wrong label": {ProviderLabel: "cloudflare"},
	} {
		t.Run(name, func(t *testing.T) {
			s := credentialsSecret("creds", labels)
			s.UID = credTestUID
			f := newCredFixture(t, removingZone(), s)
			if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
				t.Fatalf("DeleteCredentials: %v", err)
			}
			if len(f.deletes) != 0 || !f.secretExists(t) {
				t.Fatal("Secret without this provider's label was deleted")
			}
		})
	}
}

func TestDeleteCredentialsZoneNotFound(t *testing.T) {
	f := newCredFixture(t, labelledSecret())
	if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if len(f.deletes) != 0 {
		t.Fatal("delete issued for an unknown zone")
	}
}

func TestDeleteCredentialsSecretNotFound(t *testing.T) {
	f := newCredFixture(t, removingZone())
	if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if len(f.deletes) != 0 {
		t.Fatal("delete issued for a missing Secret")
	}
}

func TestDeleteCredentialsDeleteNotFoundIsNil(t *testing.T) {
	f := newCredFixture(t, removingZone(), labelledSecret())
	f.delErr = apierrors.NewNotFound(corev1.Resource("secrets"), "creds")
	if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
}

func TestDeleteCredentialsWithoutWriterDoesNothing(t *testing.T) {
	f := newCredFixture(t, removingZone(), labelledSecret())
	z := f.zones()
	z.SecretWriter = nil
	if err := z.DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if !f.secretExists(t) {
		t.Fatal("Secret deleted without a SecretWriter")
	}
}

func TestDeleteCredentialsWrapsErrorsWithoutSecretData(t *testing.T) {
	t.Run("get", func(t *testing.T) {
		f := newCredFixture(t, removingZone(), labelledSecret())
		f.getErr = errZonesBackend
		err := f.zones().DeleteCredentials(context.Background(), "example.com")
		if !errors.Is(err, errZonesBackend) {
			t.Fatalf("error = %v, want it to wrap %v", err, errZonesBackend)
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("error carries Secret data: %v", err)
		}
	})
	t.Run("delete", func(t *testing.T) {
		f := newCredFixture(t, removingZone(), labelledSecret())
		f.delErr = errZonesBackend
		err := f.zones().DeleteCredentials(context.Background(), "example.com")
		if !errors.Is(err, errZonesBackend) {
			t.Fatalf("error = %v, want it to wrap %v", err, errZonesBackend)
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("error carries Secret data: %v", err)
		}
	})
	t.Run("zone get", func(t *testing.T) {
		c := zonesFixture(t, func(client.Client, client.ObjectKey, client.Object) error { return errZonesBackend })
		z := &Zones{Zones: c, Secrets: c, SecretWriter: c, Namespace: zonesTestNamespace, Provider: "rfc2136"}
		if err := z.DeleteCredentials(context.Background(), "example.com"); !errors.Is(err, errZonesBackend) {
			t.Fatalf("error = %v, want it to wrap %v", err, errZonesBackend)
		}
	})
}

func TestWithCredentialCleanupServesDeleteCredentials(t *testing.T) {
	f := newCredFixture(t, removingZone(), labelledSecret())
	m := WithCredentialCleanup(ManagerFor("rfc2136", "test", f.zones().Open, nil), f.zones())
	d, ok := m.(managerapi.CredentialsDeleter)
	if !ok {
		t.Fatal("WithCredentialCleanup result does not implement CredentialsDeleter")
	}
	if err := d.DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if f.secretExists(t) {
		t.Fatal("credentials Secret remains")
	}
	if h, err := m.Health(context.Background()); err != nil || h.Provider != "rfc2136" {
		t.Fatalf("Health = %+v, %v; want the wrapped manager's answer", h, err)
	}
}

// The hub asks for the cleanup by domain; the object has another name.
func TestDeleteCredentialsFindsZoneByDomain(t *testing.T) {
	z := removingZone()
	z.Name = "example-com"
	f := newCredFixture(t, z, labelledSecret())
	if err := f.zones().DeleteCredentials(context.Background(), "example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if f.secretExists(t) {
		t.Fatal("credentials secret still exists")
	}
}
