package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestPKI writes a self-signed CA and a client certificate it signs into
// dir, and returns the CA, certificate and key file paths.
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
		Subject:      pkix.Name{CommonName: "dns-hub"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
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
	certFile = filepath.Join(dir, "hub.crt")
	keyFile = filepath.Join(dir, "hub.key")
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

func TestRepeatedFlagCollectsValuesInOrder(t *testing.T) {
	var r repeated
	if got := r.String(); got != "" {
		t.Fatalf("empty String() = %q, want empty", got)
	}
	for _, v := range []string{"rfc2136=https://one.test:8443", "zone=https://two.test:8443"} {
		if err := r.Set(v); err != nil {
			t.Fatalf("Set(%q): %v", v, err)
		}
	}
	if len(r) != 2 || r[0] != "rfc2136=https://one.test:8443" || r[1] != "zone=https://two.test:8443" {
		t.Fatalf("collected %v", []string(r))
	}
	want := "rfc2136=https://one.test:8443,zone=https://two.test:8443"
	if got := r.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}

func TestBuildManagersCreatesOneClientPerProvider(t *testing.T) {
	caFile, certFile, keyFile := writeTestPKI(t, t.TempDir())
	managers, err := buildManagers([]string{
		"rfc2136=https://dns-rfc2136.gameplane-system.svc:8443",
		"zone=https://dns-zone.gameplane-system.svc:8443",
	}, certFile, keyFile, caFile)
	if err != nil {
		t.Fatalf("buildManagers: %v", err)
	}
	if len(managers) != 2 {
		t.Fatalf("got %d managers, want 2", len(managers))
	}
	for _, provider := range []string{"rfc2136", "zone"} {
		if managers[provider] == nil {
			t.Errorf("no manager for provider %q", provider)
		}
	}
	if _, ok := managers["cloudflare"]; ok {
		t.Error("unexpected manager for cloudflare")
	}
}

func TestBuildManagersRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	caFile, certFile, keyFile := writeTestPKI(t, dir)
	ok := []string{"zone=https://dns-zone.gameplane-system.svc:8443"}
	absentCA := filepath.Join(dir, "absent-ca.pem")

	tests := []struct {
		name     string
		values   []string
		certFile string
		keyFile  string
		caFile   string
		want     string
	}{
		{"no manager URLs", nil, certFile, keyFile, caFile, "at least one --manager-url is required"},
		{"missing cert", ok, "", keyFile, caFile, "--tls-cert, --tls-key and --tls-ca are required"},
		{"missing key", ok, certFile, "", caFile, "--tls-cert, --tls-key and --tls-ca are required"},
		{"missing CA", ok, certFile, keyFile, "", "--tls-cert, --tls-key and --tls-ca are required"},
		{"no provider separator", []string{"zone"}, certFile, keyFile, caFile, "want provider=https://host:port"},
		{"unknown provider", []string{"cloudflare2=https://dns.test:8443"}, certFile, keyFile, caFile,
			`unknown provider "cloudflare2"`},
		{"provider given twice", []string{"zone=https://a.test:8443", "zone=https://b.test:8443"},
			certFile, keyFile, caFile, `provider "zone" given twice`},
		{"plain http address", []string{"zone=http://dns-zone.test:8443"}, certFile, keyFile, caFile,
			"must be an https URL"},
		{"address without host", []string{"zone=https://"}, certFile, keyFile, caFile, "must be an https URL"},
		{"unparseable address", []string{"zone=https://[::1"}, certFile, keyFile, caFile, "must be an https URL"},
		{"address without server name", []string{"zone=https://:8443"}, certFile, keyFile, caFile,
			"load manager TLS for zone"},
		{"unreadable CA", ok, certFile, keyFile, absentCA, "load manager TLS for zone"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			managers, err := buildManagers(tc.values, tc.certFile, tc.keyFile, tc.caFile)
			if err == nil {
				t.Fatalf("buildManagers succeeded with %d managers, want error containing %q", len(managers), tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRunRejectsInvalidFlagsBeforeClusterAccess(t *testing.T) {
	dir := t.TempDir()
	caFile, certFile, keyFile := writeTestPKI(t, dir)
	base := []string{"--cluster-id", "cluster-a", "--namespace", "gameplane-system"}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown flag", []string{"--bogus"}, "parse flags"},
		{"no cluster ID", []string{"--namespace", "gameplane-system"}, "--cluster-id is required"},
		{"no namespace", []string{"--cluster-id", "cluster-a"}, "--namespace is required"},
		{"no manager URL", base, "at least one --manager-url is required"},
		{"plain http manager", append(append([]string{}, base...),
			"--manager-url", "zone=http://dns-zone.test:8443",
			"--tls-cert", certFile, "--tls-key", keyFile, "--tls-ca", caFile), "must be an https URL"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := run(tc.args)
			if err == nil {
				t.Fatalf("run succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRunReportsClusterConfigFailureAfterManagersBuild(t *testing.T) {
	brokenKubeconfig(t)
	caFile, certFile, keyFile := writeTestPKI(t, t.TempDir())
	err := run([]string{
		"--cluster-id", "cluster-a",
		"--namespace", "gameplane-system",
		"--manager-url", "rfc2136=https://dns-rfc2136.gameplane-system.svc:8443",
		"--tls-cert", certFile,
		"--tls-key", keyFile,
		"--tls-ca", caFile,
	})
	if err == nil {
		t.Fatal("run succeeded with a broken kubeconfig, want error")
	}
	if !strings.Contains(err.Error(), "load kubernetes config") {
		t.Fatalf("error = %q, want substring %q", err, "load kubernetes config")
	}
}
