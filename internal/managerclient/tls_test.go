package managerclient

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// writeCA creates a self-signed CA in dir and returns its PEM path, certificate and key.
func writeCA(t *testing.T, dir, name string) (string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial(t),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate CA: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate CA: %v", err)
	}
	path := filepath.Join(dir, name+".pem")
	writePEM(t, path, "CERTIFICATE", der)
	return path, cert, key
}

// writeLeaf issues a certificate with the given common name and extended key
// usage, writes cert and key PEM files into dir, and returns their paths.
func writeLeaf(t *testing.T, dir, name, cn string, ca *x509.Certificate, caKey *ecdsa.PrivateKey,
	usage x509.ExtKeyUsage, dnsNames []string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(t),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate leaf: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	writePEM(t, certPath, "CERTIFICATE", der)
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	return certPath, keyPath
}

func serial(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	return n
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func TestMTLSAcceptsHubAndRejectsOthers(t *testing.T) {
	dir := t.TempDir()
	caFile, ca, caKey := writeCA(t, dir, "gameplane-test-ca")
	srvCert, srvKey := writeLeaf(t, dir, "manager", "dns-manager", ca, caKey,
		x509.ExtKeyUsageServerAuth, []string{"dns-manager.test"})
	hubCert, hubKey := writeLeaf(t, dir, "hub", "dns-hub", ca, caKey, x509.ExtKeyUsageClientAuth, nil)
	otherCert, otherKey := writeLeaf(t, dir, "other", "dns-other", ca, caKey, x509.ExtKeyUsageClientAuth, nil)
	_, rogueCA, rogueKey := writeCA(t, dir, "rogue-ca")
	rogueCert, rogueKeyFile := writeLeaf(t, dir, "rogue", "dns-hub", rogueCA, rogueKey,
		x509.ExtKeyUsageClientAuth, nil)

	serverCfg, err := managerapi.TLSConfigServer(srvCert, srvKey, caFile, "dns-hub")
	if err != nil {
		t.Fatalf("TLSConfigServer: %v", err)
	}
	srv := httptest.NewUnstartedServer(managerapi.NewHandler(&fakeManager{}))
	srv.TLS = serverCfg
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// clientFor builds a hub-side client; an empty certFile yields a client
	// that presents no certificate.
	clientFor := func(t *testing.T, certFile, keyFile string) *Client {
		t.Helper()
		var cfg *tls.Config
		if certFile == "" {
			pool := x509.NewCertPool()
			caPEM, err := os.ReadFile(caFile)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			pool.AppendCertsFromPEM(caPEM)
			cfg = &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: "dns-manager.test"}
		} else {
			var err error
			cfg, err = managerapi.TLSConfigClient(certFile, keyFile, caFile, "dns-manager.test")
			if err != nil {
				t.Fatalf("TLSConfigClient: %v", err)
			}
		}
		c, err := NewClient(srv.URL, &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		return c
	}

	t.Run("hub certificate accepted", func(t *testing.T) {
		if _, err := clientFor(t, hubCert, hubKey).Health(t.Context()); err != nil {
			t.Fatalf("Health over mTLS: %v", err)
		}
	})

	t.Run("certificate from same CA with other common name rejected", func(t *testing.T) {
		if _, err := clientFor(t, otherCert, otherKey).Health(t.Context()); err == nil {
			t.Fatal("Health succeeded for a non-hub client certificate")
		}
	})

	t.Run("certificate from untrusted CA with hub common name rejected", func(t *testing.T) {
		if _, err := clientFor(t, rogueCert, rogueKeyFile).Health(t.Context()); err == nil {
			t.Fatal("Health succeeded for a certificate from an untrusted CA")
		}
	})

	t.Run("no client certificate rejected", func(t *testing.T) {
		if _, err := clientFor(t, "", "").Health(t.Context()); err == nil {
			t.Fatal("Health succeeded without a client certificate")
		}
	})
}
