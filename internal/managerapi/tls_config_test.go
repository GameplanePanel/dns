package managerapi

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// tlsFixtures writes a CA, a manager certificate and a hub certificate into a
// fresh directory and returns the paths the TLS constructors take.
type tlsFixtures struct {
	dir     string
	caFile  string
	srvCert string
	srvKey  string
	hubCert string
	hubKey  string
	emptyCA string
	garbage string
	missing string
}

func newTLSFixtures(t *testing.T) tlsFixtures {
	t.Helper()
	dir := t.TempDir()
	caFile, ca, caKey := writeCA(t, dir, "gameplane-test-ca")
	srvCert, srvKey := writeLeaf(t, dir, "manager", "dns-manager", ca, caKey,
		x509.ExtKeyUsageServerAuth, []string{"dns-manager.test"})
	hubCert, hubKey := writeLeaf(t, dir, "hub", "dns-hub", ca, caKey, x509.ExtKeyUsageClientAuth, nil)

	emptyCA := filepath.Join(dir, "empty-ca.pem")
	if err := os.WriteFile(emptyCA, []byte("this is not a certificate\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	garbage := filepath.Join(dir, "garbage.crt")
	if err := os.WriteFile(garbage, []byte("not pem\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return tlsFixtures{
		dir:     dir,
		caFile:  caFile,
		srvCert: srvCert,
		srvKey:  srvKey,
		hubCert: hubCert,
		hubKey:  hubKey,
		emptyCA: emptyCA,
		garbage: garbage,
		missing: filepath.Join(dir, "does-not-exist.pem"),
	}
}

func TestTLSConfigServerRequiresAllowedClientName(t *testing.T) {
	f := newTLSFixtures(t)
	cfg, err := TLSConfigServer(f.srvCert, f.srvKey, f.caFile, "")
	if err == nil || cfg != nil {
		t.Fatalf("TLSConfigServer with empty client name = %v, %v; want an error", cfg, err)
	}
}

func TestTLSConfigServerLoadFailures(t *testing.T) {
	f := newTLSFixtures(t)
	cases := []struct {
		name     string
		cert     string
		key      string
		ca       string
		notExist bool
	}{
		{name: "missing certificate", cert: f.missing, key: f.srvKey, ca: f.caFile, notExist: true},
		{name: "missing key", cert: f.srvCert, key: f.missing, ca: f.caFile, notExist: true},
		{name: "certificate is not PEM", cert: f.garbage, key: f.srvKey, ca: f.caFile},
		{name: "missing CA file", cert: f.srvCert, key: f.srvKey, ca: f.missing, notExist: true},
		{name: "CA file holds no certificate", cert: f.srvCert, key: f.srvKey, ca: f.emptyCA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := TLSConfigServer(tc.cert, tc.key, tc.ca, "dns-hub")
			if err == nil || cfg != nil {
				t.Fatalf("TLSConfigServer = %v, %v; want an error", cfg, err)
			}
			if tc.notExist && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("error %v does not wrap fs.ErrNotExist", err)
			}
		})
	}
}

func TestTLSConfigServerSettingsAndClientNameCheck(t *testing.T) {
	f := newTLSFixtures(t)
	cfg, err := TLSConfigServer(f.srvCert, f.srvKey, f.caFile, "dns-hub")
	if err != nil {
		t.Fatalf("TLSConfigServer: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %#x, want TLS 1.3", cfg.MinVersion)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("ClientAuth = %v, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
	if len(cfg.Certificates) != 1 || cfg.ClientCAs == nil {
		t.Fatalf("Certificates = %d, ClientCAs nil = %v; want one certificate and a CA pool",
			len(cfg.Certificates), cfg.ClientCAs == nil)
	}
	if cfg.VerifyConnection == nil {
		t.Fatal("VerifyConnection is nil")
	}

	peer := func(cn string) tls.ConnectionState {
		return tls.ConnectionState{PeerCertificates: []*x509.Certificate{
			{Subject: pkix.Name{CommonName: cn}},
		}}
	}
	if err := cfg.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("VerifyConnection accepted a connection with no peer certificate")
	}
	if err := cfg.VerifyConnection(peer("dns-hub")); err != nil {
		t.Fatalf("VerifyConnection for the hub common name: %v", err)
	}
	if err := cfg.VerifyConnection(peer("dns-other")); err == nil {
		t.Fatal("VerifyConnection accepted a different common name")
	}
}

func TestTLSConfigClientValidation(t *testing.T) {
	f := newTLSFixtures(t)

	t.Run("empty server name is refused", func(t *testing.T) {
		cfg, err := TLSConfigClient(f.hubCert, f.hubKey, f.caFile, "")
		if err == nil || cfg != nil {
			t.Fatalf("TLSConfigClient with empty server name = %v, %v; want an error", cfg, err)
		}
	})

	cases := []struct {
		name     string
		cert     string
		key      string
		ca       string
		notExist bool
	}{
		{name: "missing client certificate", cert: f.missing, key: f.hubKey, ca: f.caFile, notExist: true},
		{name: "client certificate is not PEM", cert: f.garbage, key: f.hubKey, ca: f.caFile},
		{name: "missing CA file", cert: f.hubCert, key: f.hubKey, ca: f.missing, notExist: true},
		{name: "CA file holds no certificate", cert: f.hubCert, key: f.hubKey, ca: f.emptyCA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := TLSConfigClient(tc.cert, tc.key, tc.ca, "dns-manager.test")
			if err == nil || cfg != nil {
				t.Fatalf("TLSConfigClient = %v, %v; want an error", cfg, err)
			}
			if tc.notExist && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("error %v does not wrap fs.ErrNotExist", err)
			}
		})
	}

	t.Run("valid identity builds a TLS 1.3 client config", func(t *testing.T) {
		cfg, err := TLSConfigClient(f.hubCert, f.hubKey, f.caFile, "dns-manager.test")
		if err != nil {
			t.Fatalf("TLSConfigClient: %v", err)
		}
		if cfg.MinVersion != tls.VersionTLS13 {
			t.Fatalf("MinVersion = %#x, want TLS 1.3", cfg.MinVersion)
		}
		if cfg.ServerName != "dns-manager.test" {
			t.Fatalf("ServerName = %q", cfg.ServerName)
		}
		if len(cfg.Certificates) != 1 || cfg.RootCAs == nil {
			t.Fatalf("Certificates = %d, RootCAs nil = %v; want one certificate and a CA pool",
				len(cfg.Certificates), cfg.RootCAs == nil)
		}
	})
}
