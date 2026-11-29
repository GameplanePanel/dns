package providers

import (
	"context"
	"fmt"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Zones opens the Provider of a DNSZone. It reads the zone object through
// Zones (cached), and the credentials Secret through Secrets (uncached, so the
// manager never needs list or watch on Secrets). Only Secrets in Namespace that
// carry the provider's label are read (FR-012).
type Zones struct {
	Zones     client.Reader
	Secrets   client.Reader
	Namespace string
	Provider  string
	// Build returns the provider for the zone FQDN origin from the Secret data.
	// Build errors that are *managerapi.Error reach the hub unchanged.
	Build func(origin string, creds map[string][]byte) (Provider, error)
}

// Open implements Factory.
func (z *Zones) Open(ctx context.Context, zone string) (Provider, error) {
	var dz crd.DNSZone
	if err := z.Zones.Get(ctx, client.ObjectKey{Name: zone}, &dz); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "zone is not defined in this cluster"}
		}
		return nil, fmt.Errorf("get DNSZone %q: %w", zone, err)
	}
	if dz.Spec.Kind != crd.ZoneKindProvider || dz.Spec.Provider != z.Provider {
		return nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "zone is not served by this manager"}
	}
	ref := dz.Spec.CredentialsSecretRef
	if ref == "" {
		return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "zone has no credentials secret"}
	}
	var sec corev1.Secret
	if err := z.Secrets.Get(ctx, client.ObjectKey{Namespace: z.Namespace, Name: ref}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "credentials secret not found"}
		}
		return nil, fmt.Errorf("get credentials secret: %w", err)
	}
	if sec.Labels[CredentialsLabel] != z.Provider {
		return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "credentials secret is not labelled for this provider"}
	}
	p, err := z.Build(dz.Spec.Zone, sec.Data)
	if err != nil {
		return nil, fmt.Errorf("build provider: %w", err)
	}
	return p, nil
}
