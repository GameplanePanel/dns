package zone

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/miekg/dns"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Notifier sends NOTIFY to every allowed secondary of a hosted zone when its
// serial increases (FR-017). Each secondary is addressed by the host address
// of its allowed CIDR and gets a TSIG-signed NOTIFY; a failed send is retried
// with exponential backoff.
type Notifier struct {
	base    context.Context
	zones   client.Reader
	keys    *Keyring
	log     *slog.Logger
	port    string
	timeout time.Duration
	// attempts bounds the sends per secondary; the secondary's own refresh
	// timer covers anything that still fails after that.
	attempts int
	backoff  time.Duration
	maxWait  time.Duration
}

// NewNotifier returns a notifier whose sends stop when base is done.
func NewNotifier(base context.Context, zones client.Reader, keys *Keyring, log *slog.Logger) *Notifier {
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		base:     base,
		zones:    zones,
		keys:     keys,
		log:      log,
		port:     "53",
		timeout:  5 * time.Second,
		attempts: 8,
		backoff:  2 * time.Second,
		maxWait:  5 * time.Minute,
	}
}

// Notify starts one NOTIFY per allowed secondary of zone apex and returns
// without waiting for them. Secondaries without a usable TSIG key are skipped.
func (n *Notifier) Notify(apex string, serial uint32) {
	ctx, cancel := context.WithTimeout(n.base, 10*time.Second)
	defer cancel()
	zones, err := listHosted(ctx, n.zones)
	if err != nil {
		n.log.Error("NOTIFY skipped: list hosted zones failed", "zone", apex, "error", err)
		return
	}
	dz := findHosted(zones, apex)
	if dz == nil || dz.Spec.Hosted == nil {
		n.log.Warn("NOTIFY skipped: zone is not defined", "zone", apex)
		return
	}
	for _, sec := range dz.Spec.Hosted.Secondaries {
		prefix, err := parseSecondary(sec.Address)
		if err != nil {
			n.log.Error("NOTIFY skipped: bad secondary address", "zone", apex, "error", err)
			continue
		}
		key, ok := n.keys.ByRef(sec.TSIGSecretRef)
		if !ok {
			n.log.Error("NOTIFY skipped: no usable TSIG key", "zone", apex, "secondary", prefix.Addr().String())
			continue
		}
		go n.sendWithRetry(apex, serial, prefix.Addr(), key)
	}
}

func (n *Notifier) sendWithRetry(apex string, serial uint32, addr netip.Addr, key keyEntry) {
	wait := n.backoff
	for attempt := 1; attempt <= n.attempts; attempt++ {
		err := n.exchange(apex, addr, key)
		if err == nil {
			n.log.Info("NOTIFY acknowledged", "zone", apex, "serial", serial, "secondary", addr.String())
			return
		}
		n.log.Warn("NOTIFY failed", "zone", apex, "secondary", addr.String(), "attempt", attempt, "error", err)
		if attempt == n.attempts {
			break
		}
		select {
		case <-n.base.Done():
			return
		case <-time.After(wait):
		}
		wait *= 2
		if wait > n.maxWait {
			wait = n.maxWait
		}
	}
	n.log.Error("NOTIFY gave up", "zone", apex, "serial", serial, "secondary", addr.String())
}

func (n *Notifier) exchange(apex string, addr netip.Addr, key keyEntry) error {
	m := new(dns.Msg)
	m.SetNotify(dns.Fqdn(apex))
	m.SetTsig(key.name, dns.HmacSHA256, 300, time.Now().Unix())
	c := &dns.Client{
		Net:        "udp",
		Timeout:    n.timeout,
		TsigSecret: map[string]string{key.name: key.secretB64},
	}
	ctx, cancel := context.WithTimeout(n.base, n.timeout)
	defer cancel()
	r, _, err := c.ExchangeContext(ctx, m, net.JoinHostPort(addr.String(), n.port))
	if err != nil {
		return fmt.Errorf("exchange NOTIFY: %w", err)
	}
	if r.Rcode != dns.RcodeSuccess {
		return fmt.Errorf("secondary answered %s", dns.RcodeToString[r.Rcode])
	}
	return nil
}
