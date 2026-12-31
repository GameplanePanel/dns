// Command hub is the cluster-side DNS hub of spec 046. It reconciles
// DNSRecordSet and DNSZone objects and talks to the provider managers over
// mTLS. It has no access to Secrets.
package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/hub"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/managerclient"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

// Limits of the hub's calls to the managers: the whole call, its TLS
// handshake, and how long an idle keep-alive connection is kept.
const (
	managerCallTimeout  = 30 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
	idleConnTimeout     = 90 * time.Second
)

// repeated collects a flag that may be given several times.
type repeated []string

func (r *repeated) String() string { return strings.Join(*r, ",") }

func (r *repeated) Set(v string) error {
	*r = append(*r, v)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("dns-hub", flag.ContinueOnError)
	clusterID := fs.String("cluster-id", "", "cluster identity written into ownership markers (required)")
	namespace := fs.String("namespace", "", "release namespace, where Admin record sets live (required)")
	var managerURLs repeated
	fs.Var(&managerURLs, "manager-url", "provider=https://host:8443 for one manager; repeatable (providers: cloudflare, ovh, hetzner, rfc2136, zone)")
	tlsCert := fs.String("tls-cert", "", "client certificate for the managers")
	tlsKey := fs.String("tls-key", "", "client key for the managers")
	tlsCA := fs.String("tls-ca", "", "CA that signed the managers' certificates")
	leaderElect := fs.Bool("leader-elect", false, "run leader election before reconciling")
	metricsAddr := fs.String("metrics-bind-address", ":8443", "address the metrics endpoint binds to (mTLS, for the monitoring certificate; \"0\" turns it off)")
	probeAddr := fs.String("health-probe-bind-address", ":8081", "address the health probes bind to")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if *clusterID == "" {
		return errors.New("--cluster-id is required")
	}
	if *namespace == "" {
		return errors.New("--namespace is required")
	}

	managers, err := buildManagers(managerURLs, *tlsCert, *tlsKey, *tlsCA)
	if err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register client-go types: %w", err)
	}
	if err := crd.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register dns types: %w", err)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubernetes config: %w", err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsOptions(*metricsAddr, *tlsCert, *tlsKey, *tlsCA),
		HealthProbeBindAddress:  *probeAddr,
		LeaderElection:          *leaderElect,
		LeaderElectionID:        "dns-hub.gameplane.local",
		LeaderElectionNamespace: *namespace,
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	h, err := hub.New(hub.Options{
		Client:    mgr.GetClient(),
		Namespace: *namespace,
		ClusterID: *clusterID,
		Managers:  managers,
	})
	if err != nil {
		return fmt.Errorf("create hub: %w", err)
	}
	if err := h.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up controllers: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add readiness check: %w", err)
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}
	return nil
}

// buildManagers parses --manager-url values into one mTLS client per provider.
func buildManagers(values []string, certFile, keyFile, caFile string) (map[string]managerapi.Manager, error) {
	if len(values) == 0 {
		return nil, errors.New("at least one --manager-url is required")
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, errors.New("--tls-cert, --tls-key and --tls-ca are required")
	}
	out := make(map[string]managerapi.Manager, len(values))
	for _, v := range values {
		provider, raw, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("--manager-url %q: want provider=https://host:port", v)
		}
		if !managerapi.IsProviderType(provider) {
			return nil, fmt.Errorf("--manager-url %q: unknown provider %q", v, provider)
		}
		if _, dup := out[provider]; dup {
			return nil, fmt.Errorf("--manager-url: provider %q given twice", provider)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("--manager-url %q: the address must be an https URL", v)
		}
		// Names a bad file at the start; every connection reads the files again.
		if _, err := managerapi.TLSConfigClient(certFile, keyFile, caFile, u.Hostname()); err != nil {
			return nil, fmt.Errorf("load manager TLS for %s: %w", provider, err)
		}
		hc := &http.Client{
			Timeout: managerCallTimeout,
			// No proxy: managers are cluster Services reached directly.
			Transport: &http.Transport{
				DialTLSContext:  managerapi.DialTLS(certFile, keyFile, caFile, tlsHandshakeTimeout),
				IdleConnTimeout: idleConnTimeout,
			},
		}
		c, err := managerclient.NewClient(raw, hc)
		if err != nil {
			return nil, fmt.Errorf("create client for %s: %w", provider, err)
		}
		out[provider] = c
	}
	return out, nil
}

var refusedCallers = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "gameplane_tls_refused_callers_total",
	Help: "Callers turned away because of their certificate, by reason.",
}, []string{"reason"})

func init() { metrics.Registry.MustRegister(refusedCallers) }

// callerRefused logs and counts a refused caller. Only the name in its
// certificate is logged.
func callerRefused(reason, caller string) {
	ctrl.Log.WithName("metrics").Info("caller refused", "caller", caller, "reason", reason)
	refusedCallers.WithLabelValues(reason).Inc()
}

// metricsOptions serves the metrics endpoint over mTLS only, with the hub's own
// certificate, to the part that holds the monitoring certificate. Without a
// certificate there is no metrics endpoint.
func metricsOptions(addr, certFile, keyFile, caFile string) metricsserver.Options {
	if certFile == "" || keyFile == "" || caFile == "" {
		return metricsserver.Options{BindAddress: "0"}
	}
	return metricsserver.Options{
		BindAddress:   addr,
		SecureServing: true,
		TLSOpts: []func(*tls.Config){func(c *tls.Config) {
			managerapi.ConfigureMetrics(c, certFile, keyFile, caFile, callerRefused)
		}},
	}
}
