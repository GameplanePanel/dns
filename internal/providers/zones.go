package providers

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Zones opens the Provider of a DNSZone. It reads the zone object through
// Zones (cached), and the credentials Secret through Secrets (uncached, so the
// manager never needs list or watch on Secrets). Only Secrets in Namespace that
// carry the provider's label are read (FR-012). DeleteCredentials removes such
// a Secret through SecretWriter once its zone is removed.
type Zones struct {
	Zones     client.Reader
	Secrets   client.Reader
	Namespace string
	Provider  string
	// SecretWriter deletes the credentials Secret of a removed zone. Nil turns
	// the delete off.
	SecretWriter client.Writer
	// Build returns the provider for the zone FQDN origin from the Secret data.
	// Build errors that are *managerapi.Error reach the hub unchanged.
	Build func(origin string, creds map[string][]byte) (Provider, error)
	// Cache, when set, reuses opened providers and their record lists (see
	// Cache). Nil opens every zone afresh on every call.
	Cache *Cache
}

// find returns the DNSZone for zone, or nil when there is none. The hub names
// a zone by its domain (spec.zone, as in /v1/zones/{zone}), so the zone whose
// spec.zone matches it wins; an object of that name is the fallback.
func (z *Zones) find(ctx context.Context, zone string) (*crd.DNSZone, error) {
	var list crd.DNSZoneList
	if err := z.Zones.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list DNSZones: %w", err)
	}
	want := dnsname.Canonical(zone)
	for i := range list.Items {
		if dnsname.Canonical(list.Items[i].Spec.Zone) == want {
			return &list.Items[i], nil
		}
	}
	var dz crd.DNSZone
	if err := z.Zones.Get(ctx, client.ObjectKey{Name: zone}, &dz); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get DNSZone %q: %w", zone, err)
	}
	return &dz, nil
}

// Open implements Factory.
func (z *Zones) Open(ctx context.Context, zone string) (Provider, error) {
	dz, err := z.find(ctx, zone)
	if err != nil {
		return nil, err
	}
	if dz == nil {
		return nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "zone is not defined in this cluster"}
	}
	if dz.Spec.Kind != crd.ZoneKindProvider || dz.Spec.Provider != z.Provider {
		return nil, &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "zone is not served by this manager"}
	}
	ref := dz.Spec.CredentialsSecretRef
	if ref == "" {
		return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "zone has no credentials secret"}
	}
	cacheKey, key := dnsname.Canonical(zone), openKeyOf(dz)
	var epoch uint64
	if z.Cache != nil {
		epoch = z.Cache.epoch(cacheKey)
		if p, ok := z.Cache.provider(cacheKey, key); ok {
			return p, nil
		}
	}
	var sec corev1.Secret
	if err := z.Secrets.Get(ctx, client.ObjectKey{Namespace: z.Namespace, Name: ref}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "credentials secret not found"}
		}
		return nil, fmt.Errorf("get credentials secret: %w", err)
	}
	if sec.Labels[ProviderLabel] != z.Provider {
		return nil, &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "credentials secret is not labelled for this provider"}
	}
	p, err := z.Build(dz.Spec.Zone, sec.Data)
	if err != nil {
		return nil, fmt.Errorf("build provider: %w", err)
	}
	if z.Cache != nil {
		return z.Cache.storeIf(cacheKey, key, p, epoch), nil
	}
	return p, nil
}

// DeleteCredentials deletes the credentials Secret of a removed zone on the
// hub's request. It acts only while the DNSZone is being deleted, is of kind
// Provider for this manager's provider, carries crd.DeleteCredentialsAnnotation
// "true" and names a Secret; and only on a Secret in Namespace that carries
// this provider's label. A zone or Secret that is already gone, or one that
// does not allow the delete, is not an error. The delete is bound to the UID
// read, so a Secret recreated in between is kept. Errors never carry Secret
// data.
func (z *Zones) DeleteCredentials(ctx context.Context, zone string) error {
	dz, err := z.find(ctx, zone)
	if err != nil {
		return err
	}
	if dz == nil {
		return nil
	}
	if dz.DeletionTimestamp == nil {
		return &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "zone is not being removed"}
	}
	if dz.Annotations[crd.DeleteCredentialsAnnotation] != "true" ||
		dz.Spec.Kind != crd.ZoneKindProvider || dz.Spec.Provider != z.Provider ||
		dz.Spec.CredentialsSecretRef == "" {
		return nil
	}
	if z.SecretWriter == nil {
		return nil
	}
	var sec corev1.Secret
	key := client.ObjectKey{Namespace: z.Namespace, Name: dz.Spec.CredentialsSecretRef}
	if err := z.Secrets.Get(ctx, key, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get credentials secret of zone %q: %w", zone, err)
	}
	if sec.Labels[ProviderLabel] != z.Provider {
		return nil
	}
	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: sec.Namespace, Name: sec.Name}}
	if z.Cache != nil {
		// The zone is going away: forget its provider and records.
		z.Cache.evict(dnsname.Canonical(zone))
	}
	if err := z.SecretWriter.Delete(ctx, target, client.Preconditions{UID: &sec.UID}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete credentials secret of zone %q: %w", zone, err)
	}
	return nil
}

// credentialCleanup is a served Manager that also deletes credentials.
type credentialCleanup struct {
	managerapi.Manager
	zones *Zones
}

// DeleteCredentials implements managerapi.CredentialsDeleter.
func (c credentialCleanup) DeleteCredentials(ctx context.Context, zone string) error {
	return c.zones.DeleteCredentials(ctx, zone)
}

// WithCredentialCleanup returns m with DeleteCredentials served by z, so the
// handler answers DELETE /v1/zones/{zone}/credentials.
func WithCredentialCleanup(m managerapi.Manager, z *Zones) managerapi.Manager {
	return credentialCleanup{Manager: m, zones: z}
}
