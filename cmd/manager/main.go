// Command manager is a per-provider DNS record manager (spec 046). It serves the
// hub protocol (contracts/manager-api.md) over mTLS on --listen. It reads its
// DNSZone objects and their credentials Secrets from the cluster and never
// returns credential values. With --provider zone it is the hidden-primary zone
// manager: it also serves AXFR/IXFR and NOTIFY on --dns-listen.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/cloudflare"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/hetzner"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/ovh"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/rfc2136"
	"github.com/GameplanePanel/gameplane/dns/internal/zone"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

const (
	// keyRefreshInterval is how often the zone manager reloads its TSIG Secrets.
	keyRefreshInterval = 30 * time.Second

	// A provider manager reuses a zone's provider (and so its credentials)
	// for providerCacheTTL, and the zone's record list for the read calls for
	// readCacheTTL: long enough to serve every read of one hub reconcile from
	// one download (see providers.Cache).
	providerCacheTTL = time.Minute
	readCacheTTL     = 5 * time.Second

	// Hub listener limits. A request body (at most 8 MiB of hosted zone
	// content) must arrive within readTimeout; idle keep-alive connections
	// are closed after idleTimeout.
	readHeaderTimeout = 10 * time.Second
	readTimeout       = time.Minute
	idleTimeout       = 2 * time.Minute
	shutdownTimeout   = 10 * time.Second
)

type config struct {
	provider  string
	namespace string
	listen    string
	tlsCert   string
	tlsKey    string
	tlsCA     string
	hubCN     string
	dnsListen string
}

func parseFlags(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("dns-manager", flag.ContinueOnError)
	fs.StringVar(&cfg.provider, "provider", "", "provider type: cloudflare, ovh, hetzner, rfc2136 or zone")
	fs.StringVar(&cfg.namespace, "namespace", "", "namespace holding the credentials Secrets (for --provider zone, the TSIG Secrets)")
	fs.StringVar(&cfg.listen, "listen", ":8443", "address of the hub protocol listener (mTLS)")
	fs.StringVar(&cfg.tlsCert, "tls-cert", "", "manager certificate (PEM)")
	fs.StringVar(&cfg.tlsKey, "tls-key", "", "manager private key (PEM)")
	fs.StringVar(&cfg.tlsCA, "tls-ca", "", "CA that signed the hub's client certificate (PEM)")
	fs.StringVar(&cfg.hubCN, "hub-cn", "", "common name of the hub's client certificate; used only while the certificates name no part")
	fs.StringVar(&cfg.dnsListen, "dns-listen", ":53", "address of the zone manager DNS listener (provider zone only)")
	if err := fs.Parse(args); err != nil {
		return config{}, fmt.Errorf("parse flags: %w", err)
	}

	switch {
	case cfg.provider == "":
		return config{}, errors.New("--provider is required")
	case !managerapi.IsProviderType(cfg.provider):
		return config{}, fmt.Errorf("unknown provider %q", cfg.provider)
	}
	// Checked in this order, so the first missing flag is the one reported.
	required := []struct{ flag, value string }{
		{"--namespace", cfg.namespace},
		{"--tls-cert", cfg.tlsCert},
		{"--tls-key", cfg.tlsKey},
		{"--tls-ca", cfg.tlsCA},
		{"--hub-cn", cfg.hubCN},
	}
	for _, r := range required {
		if r.value == "" {
			return config{}, fmt.Errorf("%s is required", r.flag)
		}
	}
	return cfg, nil
}

func run(args []string) error {
	cfg, err := parseFlags(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.provider == managerapi.ProviderZone {
		return serveZone(ctx, cfg)
	}
	return serveProvider(ctx, cfg)
}

// newControllerManager returns the controller-runtime manager whose cache
// reads DNSZone objects. Metrics and health probes are off: the process serves
// its own listeners.
func newControllerManager() (ctrl.Manager, error) {
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("load cluster config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register DNS types: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register core types: %w", err)
	}
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return nil, fmt.Errorf("create controller manager: %w", err)
	}
	return mgr, nil
}

// buildProvider opens the backend of one zone for the provider type the
// manager was started with.
func buildProvider(provider, origin string, creds map[string][]byte) (providers.Provider, error) {
	switch provider {
	case "cloudflare":
		c, err := cloudflare.New(origin, creds)
		if err != nil {
			return nil, err
		}
		return c, nil
	case "ovh":
		c, err := ovh.New(origin, creds)
		if err != nil {
			return nil, err
		}
		return c, nil
	case "hetzner":
		c, err := hetzner.New(origin, creds)
		if err != nil {
			return nil, err
		}
		return c, nil
	case "rfc2136":
		c, err := rfc2136.New(origin, creds)
		if err != nil {
			return nil, err
		}
		return c, nil
	default:
		return nil, fmt.Errorf("unknown provider %q", provider)
	}
}

// serveProvider runs a provider manager (Cloudflare, OVH, Hetzner or RFC 2136):
// a controller-runtime cache for the DNSZone objects, and the hub protocol
// served over mTLS.
func serveProvider(ctx context.Context, cfg config) error {
	mgr, err := newControllerManager()
	if err != nil {
		return err
	}
	zones := &providers.Zones{
		Zones:        mgr.GetClient(),
		Secrets:      mgr.GetAPIReader(),
		SecretWriter: mgr.GetClient(),
		Namespace:    cfg.namespace,
		Provider:     cfg.provider,
		Build: func(origin string, creds map[string][]byte) (providers.Provider, error) {
			return buildProvider(cfg.provider, origin, creds)
		},
		Cache: &providers.Cache{ProviderTTL: providerCacheTTL, ReadTTL: readCacheTTL},
	}
	handler := managerapi.NewHandler(providers.WithCredentialCleanup(providers.ManagerFor(cfg.provider, Version, zones.Open, nil), zones))
	return runHubListener(ctx, cfg, mgr, handler)
}

// serveZone runs the hidden-primary zone manager (spec 046, FR-016..FR-019): the
// hub protocol for PUT /v1/hosted, and the DNS listener that serves transfers
// to the allowed secondaries. TSIG keys are reloaded on a timer.
func serveZone(ctx context.Context, cfg config) error {
	mgr, err := newControllerManager()
	if err != nil {
		return err
	}
	log := slog.Default()
	keys := zone.NewKeyring()
	store := zone.NewStore()
	notifier := zone.NewNotifier(ctx, mgr.GetClient(), keys, log)
	zm := zone.NewManager(mgr.GetClient(), store, notifier, Version, log)
	dnsServer := zone.NewServer(mgr.GetClient(), store, keys, log)

	background := []func(context.Context) error{
		afterCacheSync(mgr.GetCache(), func(ctx context.Context) error {
			keys.Run(ctx, mgr.GetClient(), mgr.GetAPIReader(), cfg.namespace, keyRefreshInterval, func(err error) {
				log.Error("reload TSIG secrets", "error", err)
			})
			return nil
		}),
		func(ctx context.Context) error {
			return dnsServer.Serve(ctx, cfg.dnsListen)
		},
	}
	return runHubListener(ctx, cfg, mgr, managerapi.NewHandler(zm), background...)
}

// cacheSyncer is the part of the controller cache that afterCacheSync needs.
type cacheSyncer interface {
	WaitForCacheSync(ctx context.Context) bool
}

// afterCacheSync runs fn once the cache has started. The services start next to
// the controller manager, and a read through the cache fails until it has
// started: the first key load would fail and only be retried a full
// keyRefreshInterval later. The wait only fails when ctx ends.
func afterCacheSync(cache cacheSyncer, fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if !cache.WaitForCacheSync(ctx) {
			return nil
		}
		return fn(ctx)
	}
}

// runHubListener starts the controller cache, the hub protocol over mTLS and any
// background services, and runs until ctx ends or one of them fails.
func runHubListener(ctx context.Context, cfg config, mgr ctrl.Manager, handler http.Handler, background ...func(context.Context) error) error {
	tlsCfg, err := managerapi.TLSConfigServer(cfg.tlsCert, cfg.tlsKey, cfg.tlsCA, cfg.hubCN)
	if err != nil {
		return fmt.Errorf("configure mTLS: %w", err)
	}
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mgrErr := make(chan error, 1)
	go func() { mgrErr <- mgr.Start(ctx) }()
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServeTLS("", "") }()
	bgErr := make(chan error, len(background))
	for _, fn := range background {
		go func(fn func(context.Context) error) { bgErr <- fn(ctx) }(fn)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-srvErr:
		runErr = fmt.Errorf("serve hub protocol: %w", err)
	case err := <-mgrErr:
		runErr = fmt.Errorf("controller manager: %w", err)
	case err := <-bgErr:
		runErr = fmt.Errorf("background service: %w", err)
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && runErr == nil {
		runErr = fmt.Errorf("shut down hub listener: %w", err)
	}
	return runErr
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
