package zone

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
)

// TSIGLabelValue is the value of the gameplane.io/dns-credentials label that
// a TSIG Secret of a hosted zone must carry. The zone manager reads no other
// Secrets (FR-012).
const TSIGLabelValue = "zone"

// keyEntry is one TSIG key. The secret is kept in both forms: the decoded bytes
// for signing and the base64 text for miekg's client.
type keyEntry struct {
	name      string // canonical key name (lowercase FQDN)
	secret    []byte
	secretB64 string
}

// Keyring holds the TSIG keys of the hosted zones' secondaries. It is the
// miekg TsigProvider of the zone server and the signer of NOTIFY messages.
// Secret values are never logged or returned.
type Keyring struct {
	mu     sync.RWMutex
	byName map[string]keyEntry // canonical key name -> key
	byRef  map[string]keyEntry // tsigSecretRef (Secret name) -> key
}

// NewKeyring returns an empty keyring.
func NewKeyring() *Keyring {
	return &Keyring{byName: map[string]keyEntry{}, byRef: map[string]keyEntry{}}
}

// Refresh reloads the TSIG Secrets that the hosted zones of zones reference.
// Each Secret must sit in namespace, carry the gameplane.io/dns-credentials
// label with the value TSIGLabelValue, and hold the keys name, algorithm
// (hmac-sha256) and secret (base64). Secrets that fail are left out and
// reported by name only; the other keys stay usable.
func (k *Keyring) Refresh(ctx context.Context, secrets client.Reader, namespace string, zones []crd.DNSZone) error {
	byRef := map[string]keyEntry{}
	byName := map[string]keyEntry{}
	var errs []error
	for i := range zones {
		z := &zones[i]
		if z.Spec.Kind != crd.ZoneKindHosted || z.Spec.Hosted == nil {
			continue
		}
		for _, sec := range z.Spec.Hosted.Secondaries {
			ref := sec.TSIGSecretRef
			if ref == "" {
				continue
			}
			if _, done := byRef[ref]; done {
				continue
			}
			entry, err := loadKey(ctx, secrets, namespace, ref)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if other, dup := byName[entry.name]; dup && other.secretB64 != entry.secretB64 {
				errs = append(errs, fmt.Errorf("TSIG secret %s reuses the key name of another secret with a different value", ref))
				continue
			}
			byRef[ref] = entry
			byName[entry.name] = entry
		}
	}
	k.mu.Lock()
	k.byRef = byRef
	k.byName = byName
	k.mu.Unlock()
	return errors.Join(errs...)
}

// Run refreshes the keyring now and then every interval until ctx ends.
func (k *Keyring) Run(ctx context.Context, zones client.Reader, secrets client.Reader, namespace string, every time.Duration, errf func(error)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := k.refreshFrom(ctx, zones, secrets, namespace); err != nil && errf != nil {
			errf(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (k *Keyring) refreshFrom(ctx context.Context, zones client.Reader, secrets client.Reader, namespace string) error {
	list, err := listHosted(ctx, zones)
	if err != nil {
		return err
	}
	return k.Refresh(ctx, secrets, namespace, list)
}

func loadKey(ctx context.Context, secrets client.Reader, namespace, ref string) (keyEntry, error) {
	var sec corev1.Secret
	if err := secrets.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return keyEntry{}, fmt.Errorf("TSIG secret %s not found", ref)
		}
		return keyEntry{}, fmt.Errorf("get TSIG secret %s: %w", ref, err)
	}
	if sec.Labels[providers.CredentialsLabel] != TSIGLabelValue {
		return keyEntry{}, fmt.Errorf("TSIG secret %s is not labelled for the zone manager", ref)
	}
	name := strings.TrimSpace(string(sec.Data["name"]))
	if _, ok := dns.IsDomainName(name); !ok || name == "" {
		return keyEntry{}, fmt.Errorf("TSIG secret %s has no valid key name", ref)
	}
	if dns.CanonicalName(string(sec.Data["algorithm"])) != dns.HmacSHA256 {
		return keyEntry{}, fmt.Errorf("TSIG secret %s does not use %s", ref, "hmac-sha256")
	}
	b64 := strings.TrimSpace(string(sec.Data["secret"]))
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 {
		return keyEntry{}, fmt.Errorf("TSIG secret %s holds no valid base64 secret", ref)
	}
	return keyEntry{name: dns.CanonicalName(dns.Fqdn(name)), secret: raw, secretB64: b64}, nil
}

// ByRef returns the key of a tsigSecretRef.
func (k *Keyring) ByRef(ref string) (keyEntry, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	e, ok := k.byRef[ref]
	return e, ok
}

// Generate implements dns.TsigProvider. It signs msg with the key named by t.
// Only hmac-sha256 is accepted.
func (k *Keyring) Generate(msg []byte, t *dns.TSIG) ([]byte, error) {
	k.mu.RLock()
	e, ok := k.byName[dns.CanonicalName(t.Hdr.Name)]
	k.mu.RUnlock()
	if !ok {
		return nil, dns.ErrSecret
	}
	if dns.CanonicalName(t.Algorithm) != dns.HmacSHA256 {
		return nil, dns.ErrKeyAlg
	}
	var h hash.Hash = hmac.New(sha256.New, e.secret)
	h.Write(msg)
	return h.Sum(nil), nil
}

// Verify implements dns.TsigProvider. It checks the MAC of msg against t.
func (k *Keyring) Verify(msg []byte, t *dns.TSIG) error {
	b, err := k.Generate(msg, t)
	if err != nil {
		return err
	}
	mac, err := hex.DecodeString(t.MAC)
	if err != nil {
		return dns.ErrSig
	}
	if !hmac.Equal(b, mac) {
		return dns.ErrSig
	}
	return nil
}

// listHosted returns every DNSZone of kind Hosted.
func listHosted(ctx context.Context, zones client.Reader) ([]crd.DNSZone, error) {
	var list crd.DNSZoneList
	if err := zones.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list DNSZones: %w", err)
	}
	out := make([]crd.DNSZone, 0, len(list.Items))
	for _, z := range list.Items {
		if z.Spec.Kind == crd.ZoneKindHosted {
			out = append(out, z)
		}
	}
	return out, nil
}
