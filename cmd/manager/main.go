// Command manager is a per-provider DNS record manager (spec 046). It serves the
// hub protocol (contracts/manager-api.md) over mTLS on --listen. It reads its
// DNSZone objects and their credentials Secrets from the cluster and never
// returns credential values.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/rfc2136"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

// errZoneNotWired is returned for --provider zone until the zone manager is wired in.
var errZoneNotWired = errors.New("provider zone is not wired in this build; the hidden-primary zone manager is not yet available")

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
	fs.StringVar(&cfg.namespace, "namespace", "", "release namespace holding the credentials Secrets")
	fs.StringVar(&cfg.listen, "listen", ":8443", "address of the hub protocol listener (mTLS)")
	fs.StringVar(&cfg.tlsCert, "tls-cert", "", "manager certificate (PEM)")
	fs.StringVar(&cfg.tlsKey, "tls-key", "", "manager private key (PEM)")
	fs.StringVar(&cfg.tlsCA, "tls-ca", "", "CA that signed the hub's client certificate (PEM)")
	fs.StringVar(&cfg.hubCN, "hub-cn", "", "common name of the one allowed hub client certificate")
	fs.StringVar(&cfg.dnsListen, "dns-listen", ":53", "address of the zone manager DNS listener (provider zone only)")
	if err := fs.Parse(args); err != nil {
		return config{}, fmt.Errorf("parse flags: %w", err)
	}

	switch cfg.provider {
	case "rfc2136", "zone":
	case "cloudflare", "ovh", "hetzner":
		return config{}, fmt.Errorf("provider %q is not built in this version", cfg.provider)
	case "":
		return config{}, errors.New("--provider is required")
	default:
		return config{}, fmt.Errorf("unknown provider %q", cfg.provider)
	}
	required := map[string]string{
		"--namespace": cfg.namespace,
		"--tls-cert":  cfg.tlsCert,
		"--tls-key":   cfg.tlsKey,
		"--tls-ca":    cfg.tlsCA,
		"--hub-cn":    cfg.hubCN,
	}
	for _, flagName := range []string{"--namespace", "--tls-cert", "--tls-key", "--tls-ca", "--hub-cn"} {
		if required[flagName] == "" {
			return config{}, fmt.Errorf("%s is required", flagName)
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

	if cfg.provider == "zone" {
		return errZoneNotWired
	}
	return serveRFC2136(ctx, cfg)
}

// serveRFC2136 runs the RFC 2136 manager: a controller-runtime cache for the
// DNSZone objects, and the hub protocol served over mTLS.
func serveRFC2136(ctx context.Context, cfg config) error {
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load cluster config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register DNS types: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register core types: %w", err)
	}
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return fmt.Errorf("create controller manager: %w", err)
	}

	zones := &providers.Zones{
		Zones:     mgr.GetClient(),
		Secrets:   mgr.GetAPIReader(),
		Namespace: cfg.namespace,
		Provider:  "rfc2136",
		Build: func(origin string, creds map[string][]byte) (providers.Provider, error) {
			c, err := rfc2136.New(origin, creds)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	}
	tlsCfg, err := managerapi.TLSConfigServer(cfg.tlsCert, cfg.tlsKey, cfg.tlsCA, cfg.hubCN)
	if err != nil {
		return fmt.Errorf("configure mTLS: %w", err)
	}
	handler := managerapi.NewHandler(providers.ManagerFor("rfc2136", Version, zones.Open, nil))
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
	}

	mgrErr := make(chan error, 1)
	go func() { mgrErr <- mgr.Start(ctx) }()
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServeTLS("", "") }()

	select {
	case <-ctx.Done():
	case err := <-srvErr:
		return fmt.Errorf("serve hub protocol: %w", err)
	case err := <-mgrErr:
		return fmt.Errorf("controller manager: %w", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down hub listener: %w", err)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
