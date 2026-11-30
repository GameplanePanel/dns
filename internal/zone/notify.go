package zone

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/miekg/dns"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Notifier sends NOTIFY to every allowed secondary of a hosted zone when its
// serial increases (FR-017). Each secondary is addressed by the host address
// of its allowed CIDR and gets a TSIG-signed NOTIFY; a failed send is retried
// with exponential backoff.
type Notifier struct {
	// stopped closes when the manager shuts down; pending sends stop then.
	stopped <-chan struct{}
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
		stopped:  base.Done(),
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
// The sends outlive ctx (the request that brought the content) and stop when
// the notifier's base context is done.
func (n *Notifier) Notify(ctx context.Context, apex string, serial uint32) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	finished := make(chan struct{})
	go func() {
		select {
		case <-n.stopped:
			cancel()
		case <-finished:
		}
	}()
	go func() {
		defer cancel()
		defer close(finished)
		n.notifyAll(ctx, apex, serial)
	}()
}

// notifyAll sends the NOTIFY to every allowed secondary and waits for them.
func (n *Notifier) notifyAll(ctx context.Context, apex string, serial uint32) {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	zones, err := listHosted(listCtx, n.zones)
	cancel()
	if err != nil {
		n.log.Error("NOTIFY skipped: list hosted zones failed", "zone", apex, "error", err)
		return
	}
	dz := findHosted(zones, apex)
	if dz == nil || dz.Spec.Hosted == nil {
		n.log.Warn("NOTIFY skipped: zone is not defined", "zone", apex)
		return
	}
	var wg sync.WaitGroup
	for _, sec := range dz.Spec.Hosted.Secondaries {
		prefix, err := parseSecondary(sec.Address)
		if err != nil {
			n.log.Error("NOTIFY skipped: bad secondary address", "zone", apex, "error", err)
			continue
		}
		key, ok := n.keys.byRefKey(sec.TSIGSecretRef)
		if !ok {
			n.log.Error("NOTIFY skipped: no usable TSIG key", "zone", apex, "secondary", prefix.Addr().String())
			continue
		}
		wg.Go(func() { n.sendWithRetry(ctx, apex, serial, prefix.Addr(), key) })
	}
	wg.Wait()
}

func (n *Notifier) sendWithRetry(ctx context.Context, apex string, serial uint32, addr netip.Addr, key keyEntry) {
	wait := n.backoff
	for attempt := 1; attempt <= n.attempts; attempt++ {
		err := n.exchange(ctx, apex, addr, key)
		if err == nil {
			n.log.Info("NOTIFY acknowledged", "zone", apex, "serial", serial, "secondary", addr.String())
			return
		}
		n.log.Warn("NOTIFY failed", "zone", apex, "secondary", addr.String(), "attempt", attempt, "error", err)
		if attempt == n.attempts {
			break
		}
		select {
		case <-ctx.Done():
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

func (n *Notifier) exchange(ctx context.Context, apex string, addr netip.Addr, key keyEntry) error {
	m := new(dns.Msg)
	m.SetNotify(dns.Fqdn(apex))
	m.SetTsig(key.name, dns.HmacSHA256, 300, time.Now().Unix())
	c := &dns.Client{
		Net:        "udp",
		Timeout:    n.timeout,
		TsigSecret: map[string]string{key.name: key.secretB64},
	}
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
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
