package providers

import (
	"context"
	"errors"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const zonesTestNamespace = "gameplane-dns"

var errZonesBackend = errors.New("apiserver unavailable")

// zonesFixture builds a fake client that holds the crd and core types.
// get, when non-nil, replaces Get: it receives the underlying client and decides
// whether to fail or delegate.
func zonesFixture(t *testing.T, get func(client.Client, client.ObjectKey, client.Object) error, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatalf("crd scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("core scheme: %v", err)
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	if get == nil {
		return base
	}
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(_ context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			return get(c, key, obj)
		},
	})
}

func providerZone(name, origin, kind, provider, secretRef string) *crd.DNSZone {
	return &crd.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: crd.DNSZoneSpec{
			Zone:                 origin,
			Kind:                 kind,
			Provider:             provider,
			CredentialsSecretRef: secretRef,
		},
	}
}

func credentialsSecret(name string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: zonesTestNamespace, Labels: labels},
		Data:       map[string][]byte{"token": []byte("s3cr3t")},
	}
}

// zonesFor returns a Zones reader for provider "rfc2136" over c whose Build
// returns build's result.
func zonesFor(c client.Reader, build func(string, map[string][]byte) (Provider, error)) *Zones {
	return &Zones{
		Zones:     c,
		Secrets:   c,
		Namespace: zonesTestNamespace,
		Provider:  "rfc2136",
		Build:     build,
	}
}

func unusedBuild(string, map[string][]byte) (Provider, error) {
	return nil, errors.New("build must not run for this case")
}

func TestZonesOpenRefusesUnusableZones(t *testing.T) {
	cases := []struct {
		name     string
		objs     []client.Object
		zone     string
		wantCode string
	}{
		{
			name:     "zone not found",
			zone:     "missing",
			wantCode: managerapi.CodeZoneNotFound,
		},
		{
			name:     "zone served by another provider",
			objs:     []client.Object{providerZone("example", "example.com", crd.ZoneKindProvider, "cloudflare", "creds")},
			zone:     "example",
			wantCode: managerapi.CodeZoneNotFound,
		},
		{
			name:     "hosted zone is not served by a provider manager",
			objs:     []client.Object{providerZone("example", "example.com", crd.ZoneKindHosted, "rfc2136", "creds")},
			zone:     "example",
			wantCode: managerapi.CodeZoneNotFound,
		},
		{
			name:     "zone without credentials secret reference",
			objs:     []client.Object{providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "")},
			zone:     "example",
			wantCode: managerapi.CodeCredentialsRejected,
		},
		{
			name:     "credentials secret missing",
			objs:     []client.Object{providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds")},
			zone:     "example",
			wantCode: managerapi.CodeCredentialsRejected,
		},
		{
			name: "credentials secret without the provider label",
			objs: []client.Object{
				providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
				credentialsSecret("creds", nil),
			},
			zone:     "example",
			wantCode: managerapi.CodeCredentialsRejected,
		},
		{
			name: "credentials secret labelled for another provider",
			objs: []client.Object{
				providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
				credentialsSecret("creds", map[string]string{ProviderLabel: "cloudflare"}),
			},
			zone:     "example",
			wantCode: managerapi.CodeCredentialsRejected,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := zonesFixture(t, nil, tc.objs...)
			z := zonesFor(c, unusedBuild)
			_, err := z.Open(t.Context(), tc.zone)
			if err == nil {
				t.Fatal("Open succeeded, want an error")
			}
			if got := codeOf(t, err); got != tc.wantCode {
				t.Fatalf("code = %q, want %q", got, tc.wantCode)
			}
		})
	}
}

func TestZonesOpenBuildErrors(t *testing.T) {
	objs := []client.Object{
		providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
		credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}),
	}

	t.Run("managerapi error from Build reaches the caller", func(t *testing.T) {
		c := zonesFixture(t, nil, objs...)
		z := zonesFor(c, func(string, map[string][]byte) (Provider, error) {
			return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "bad key"}
		})
		_, err := z.Open(t.Context(), "example")
		if got := codeOf(t, err); got != managerapi.CodeCredentialsRejected {
			t.Fatalf("code = %q, want credentials_rejected", got)
		}
	})

	t.Run("plain Build error is wrapped, not converted", func(t *testing.T) {
		c := zonesFixture(t, nil, objs...)
		z := zonesFor(c, func(string, map[string][]byte) (Provider, error) {
			return nil, errZonesBackend
		})
		_, err := z.Open(t.Context(), "example")
		if !errors.Is(err, errZonesBackend) {
			t.Fatalf("Open error = %v, want it to wrap the Build error", err)
		}
		var me *managerapi.Error
		if errors.As(err, &me) {
			t.Fatalf("plain Build error became a protocol error: %+v", me)
		}
	})
}

func TestZonesOpenPassesStorageErrorsThrough(t *testing.T) {
	t.Run("zone read failure", func(t *testing.T) {
		get := func(c client.Client, key client.ObjectKey, obj client.Object) error {
			if _, ok := obj.(*crd.DNSZone); ok {
				return errZonesBackend
			}
			return c.Get(t.Context(), key, obj)
		}
		c := zonesFixture(t, get, providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"))
		_, err := zonesFor(c, unusedBuild).Open(t.Context(), "example")
		if !errors.Is(err, errZonesBackend) {
			t.Fatalf("Open error = %v, want the read failure", err)
		}
	})

	t.Run("secret read failure", func(t *testing.T) {
		get := func(c client.Client, key client.ObjectKey, obj client.Object) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errZonesBackend
			}
			return c.Get(t.Context(), key, obj)
		}
		c := zonesFixture(t, get,
			providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
			credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}))
		_, err := zonesFor(c, unusedBuild).Open(t.Context(), "example")
		if !errors.Is(err, errZonesBackend) {
			t.Fatalf("Open error = %v, want the secret read failure", err)
		}
	})
}

func TestZonesOpenBuildsProviderFromSecret(t *testing.T) {
	want := newMem()
	c := zonesFixture(t, nil,
		providerZone("example", "example.com", crd.ZoneKindProvider, "rfc2136", "creds"),
		credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}))

	var gotOrigin string
	var gotToken []byte
	z := zonesFor(c, func(origin string, creds map[string][]byte) (Provider, error) {
		gotOrigin = origin
		gotToken = creds["token"]
		return want, nil
	})
	got, err := z.Open(t.Context(), "example")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got != Provider(want) {
		t.Fatalf("Open returned %v, want the provider Build returned", got)
	}
	if gotOrigin != "example.com" {
		t.Fatalf("Build origin = %q, want the DNSZone spec zone", gotOrigin)
	}
	if string(gotToken) != "s3cr3t" {
		t.Fatalf("Build credentials token = %q, want the secret data", gotToken)
	}
}

// The hub names a zone by its domain (spec.zone), whatever the object is called.
func TestZonesOpenFindsZoneByDomain(t *testing.T) {
	c := zonesFixture(t, nil,
		providerZone("test-lan", "test.lan", crd.ZoneKindProvider, "rfc2136", "creds"),
		credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}))
	for _, zone := range []string{"test.lan", "Test.LAN."} {
		var origin string
		build := func(o string, _ map[string][]byte) (Provider, error) {
			origin = o
			return nil, nil
		}
		if _, err := zonesFor(c, build).Open(t.Context(), zone); err != nil {
			t.Fatalf("Open(%q): %v", zone, err)
		}
		if origin != "test.lan" {
			t.Fatalf("Open(%q) built origin %q, want test.lan", zone, origin)
		}
	}
}

func TestZonesOpenPassesListErrorsThrough(t *testing.T) {
	base := zonesFixture(t, nil)
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errZonesBackend
		},
	})
	if _, err := zonesFor(c, unusedBuild).Open(t.Context(), "test.lan"); !errors.Is(err, errZonesBackend) {
		t.Fatalf("Open error = %v, want the list failure", err)
	}
}
