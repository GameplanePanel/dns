package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
)

// validManagerArgs returns a complete flag set for provider.
func validManagerArgs(provider string) []string {
	return []string{
		"--provider", provider,
		"--namespace", "gameplane-system",
		"--tls-cert", "/certs/tls.crt",
		"--tls-key", "/certs/tls.key",
		"--tls-ca", "/certs/ca.crt",
		"--hub-cn", "dns-hub",
	}
}

// withoutFlag returns args with the named flag and its value removed.
func withoutFlag(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == name {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// brokenKubeconfig points KUBECONFIG at a file that is not valid YAML, so that
// ctrl.GetConfig fails without ever contacting a cluster.
func brokenKubeconfig(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte("apiVersion: [unclosed\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("KUBECONFIG", path)
}

// writeTestPKI writes a self-signed CA and a server certificate it signs into
// dir and returns the CA, certificate and key file paths. No handshake is ever
// performed, so only the files need to load.
func writeTestPKI(t *testing.T, dir string) (caFile, certFile, keyFile string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey CA: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gameplane-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate CA: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey leaf: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "dns-manager"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate leaf: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}

	caFile = filepath.Join(dir, "ca.pem")
	certFile = filepath.Join(dir, "manager.crt")
	keyFile = filepath.Join(dir, "manager.key")
	writePEMFile(t, caFile, "CERTIFICATE", caDER)
	writePEMFile(t, certFile, "CERTIFICATE", leafDER)
	writePEMFile(t, keyFile, "EC PRIVATE KEY", keyDER)
	return caFile, certFile, keyFile
}

func writePEMFile(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

// fakeManager stands in for the controller-runtime manager. Only Start is
// called by runHubListener; any other method panics on the nil embedded
// interface, which is the intent.
type fakeManager struct {
	ctrl.Manager
	start func(ctx context.Context) error
}

func (f fakeManager) Start(ctx context.Context) error { return f.start(ctx) }

func TestParseFlagsAcceptsBuiltInProviders(t *testing.T) {
	for _, provider := range []string{"rfc2136", "zone"} {
		t.Run(provider, func(t *testing.T) {
			cfg, err := parseFlags(validManagerArgs(provider))
			if err != nil {
				t.Fatalf("parseFlags: %v", err)
			}
			want := config{
				provider:  provider,
				namespace: "gameplane-system",
				listen:    ":8443",
				tlsCert:   "/certs/tls.crt",
				tlsKey:    "/certs/tls.key",
				tlsCA:     "/certs/ca.crt",
				hubCN:     "dns-hub",
				dnsListen: ":53",
			}
			if cfg != want {
				t.Fatalf("config = %+v, want %+v", cfg, want)
			}
		})
	}
}

func TestParseFlagsHonoursListenOverrides(t *testing.T) {
	args := append(validManagerArgs("zone"), "--listen", ":9443", "--dns-listen", "127.0.0.1:5353")
	cfg, err := parseFlags(args)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.listen != ":9443" {
		t.Errorf("listen = %q, want :9443", cfg.listen)
	}
	if cfg.dnsListen != "127.0.0.1:5353" {
		t.Errorf("dnsListen = %q, want 127.0.0.1:5353", cfg.dnsListen)
	}
}

func TestParseFlagsRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no arguments", nil, "--provider is required"},
		{"unbuilt provider", validManagerArgs("cloudflare"), "is not built in this version"},
		{"unbuilt ovh", validManagerArgs("ovh"), "is not built in this version"},
		{"unknown provider", validManagerArgs("bogus"), `unknown provider "bogus"`},
		{"missing namespace", withoutFlag(validManagerArgs("zone"), "--namespace"), "--namespace is required"},
		{"missing tls-cert", withoutFlag(validManagerArgs("zone"), "--tls-cert"), "--tls-cert is required"},
		{"missing tls-key", withoutFlag(validManagerArgs("rfc2136"), "--tls-key"), "--tls-key is required"},
		{"missing tls-ca", withoutFlag(validManagerArgs("rfc2136"), "--tls-ca"), "--tls-ca is required"},
		{"missing hub-cn", withoutFlag(validManagerArgs("zone"), "--hub-cn"), "--hub-cn is required"},
		{"unknown flag", []string{"--bogus"}, "parse flags"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseFlags(tc.args)
			if err == nil {
				t.Fatalf("parseFlags succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRunRejectsInvalidFlagsBeforeStarting(t *testing.T) {
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "--provider is required") {
		t.Fatalf("run(nil) error = %v, want --provider is required", err)
	}
	if err := run([]string{"--provider", "cloudflare"}); err == nil ||
		!strings.Contains(err.Error(), "is not built in this version") {
		t.Fatalf("run(cloudflare) error = %v, want not built in this version", err)
	}
}

func TestNewControllerManagerReportsClusterConfigFailure(t *testing.T) {
	brokenKubeconfig(t)
	mgr, err := newControllerManager()
	if err == nil {
		t.Fatalf("newControllerManager succeeded with a broken kubeconfig (manager %v)", mgr)
	}
	if !strings.Contains(err.Error(), "load cluster config") {
		t.Fatalf("error = %q, want substring %q", err, "load cluster config")
	}
}

func TestRunReportsClusterConfigFailureForEachProvider(t *testing.T) {
	brokenKubeconfig(t)
	for _, provider := range []string{"rfc2136", "zone"} {
		t.Run(provider, func(t *testing.T) {
			err := run(validManagerArgs(provider))
			if err == nil {
				t.Fatal("run succeeded with a broken kubeconfig, want error")
			}
			if !strings.Contains(err.Error(), "load cluster config") {
				t.Fatalf("error = %q, want substring %q", err, "load cluster config")
			}
		})
	}
}

func TestRunHubListenerRejectsBadTLSBeforeServing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.pem")
	tests := []struct {
		name string
		cfg  config
		want string
	}{
		{
			name: "empty hub common name",
			cfg:  config{tlsCert: missing, tlsKey: missing, tlsCA: missing, hubCN: ""},
			want: "configure mTLS: managerapi: allowed client common name is required",
		},
		{
			name: "unreadable key pair",
			cfg:  config{tlsCert: missing, tlsKey: missing, tlsCA: missing, hubCN: "dns-hub"},
			want: "configure mTLS: managerapi: load key pair",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The manager is nil on purpose: the TLS check fails before the
			// controller cache or the listener is touched.
			err := runHubListener(t.Context(), tc.cfg, nil, http.NotFoundHandler())
			if err == nil {
				t.Fatal("runHubListener succeeded, want TLS error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

// listenerConfig returns a valid TLS config for runHubListener that listens on
// addr, with certificate files written into t.TempDir().
func listenerConfig(t *testing.T, addr string) config {
	t.Helper()
	caFile, certFile, keyFile := writeTestPKI(t, t.TempDir())
	return config{
		provider:  "zone",
		namespace: "gameplane-system",
		listen:    addr,
		tlsCert:   certFile,
		tlsKey:    keyFile,
		tlsCA:     caFile,
		hubCN:     "dns-hub",
	}
}

func TestRunHubListenerReturnsManagerFailure(t *testing.T) {
	cfg := listenerConfig(t, "127.0.0.1:0")
	mgr := fakeManager{start: func(context.Context) error { return errors.New("cache sync failed") }}
	err := runHubListener(t.Context(), cfg, mgr, http.NotFoundHandler())
	if err == nil || !strings.Contains(err.Error(), "controller manager: cache sync failed") {
		t.Fatalf("runHubListener error = %v, want controller manager failure", err)
	}
}

func TestRunHubListenerReturnsBackgroundFailure(t *testing.T) {
	cfg := listenerConfig(t, "127.0.0.1:0")
	// The manager only returns once the context is cancelled, which
	// runHubListener does after it has picked up the background error.
	mgr := fakeManager{start: func(ctx context.Context) error { <-ctx.Done(); return nil }}
	background := func(context.Context) error { return errors.New("key reload stopped") }
	err := runHubListener(t.Context(), cfg, mgr, http.NotFoundHandler(), background)
	if err == nil || !strings.Contains(err.Error(), "background service: key reload stopped") {
		t.Fatalf("runHubListener error = %v, want background service failure", err)
	}
}

func TestRunHubListenerReportsBindFailure(t *testing.T) {
	// Hold the port so that the hub listener cannot bind to it. Binding fails
	// locally, so no traffic leaves the loopback interface.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	cfg := listenerConfig(t, ln.Addr().String())
	mgr := fakeManager{start: func(ctx context.Context) error { <-ctx.Done(); return nil }}
	err = runHubListener(t.Context(), cfg, mgr, http.NotFoundHandler())
	if err == nil || !strings.Contains(err.Error(), "serve hub protocol") {
		t.Fatalf("runHubListener error = %v, want serve hub protocol failure", err)
	}
}
