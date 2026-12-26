package managerapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

// identityCA issues certificates that name a Gameplane part, into one folder
// per part with the file names of a mounted Secret.
type identityCA struct {
	file string
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newIdentityCA(t *testing.T) identityCA {
	t.Helper()
	file, cert, key := writeCA(t, t.TempDir(), "gameplane-ca")
	return identityCA{file: file, cert: cert, key: key}
}

func (ca identityCA) issue(t *testing.T, dir string, identity string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial(t), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	if identity != "" {
		uri, err := url.Parse(identity)
		if err != nil {
			t.Fatal(err)
		}
		template.URIs = []*url.URL{uri}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	writePEM(t, certFile, "CERTIFICATE", der)
	writePEM(t, keyFile, "EC PRIVATE KEY", keyDER)
	return certFile, keyFile
}

const system = "spiffe://gameplane.internal/ns/gameplane-system/part/"

func serveManager(t *testing.T, certFile, keyFile, caFile string) string {
	t.Helper()
	config, err := TLSConfigServer(certFile, keyFile, caFile, "gameplane-dns-hub")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	srv.TLS = config
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

func callManager(t *testing.T, target, certFile, keyFile, caFile string) error {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, DialTLSContext: DialTLS(certFile, keyFile, caFile, 5*time.Second)}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func TestHubAndManagerCheckEachOthersPart(t *testing.T) {
	ca := newIdentityCA(t)
	for _, tc := range []struct {
		name, manager, hub string
		want               bool
	}{
		{"hub and manager", system + "dns-manager", system + "dns-hub", true},
		{"the API is not the hub", system + "dns-manager", system + "api", false},
		{"a manager is not the hub", system + "dns-manager", system + "dns-manager", false},
		{"a caller without identity", system + "dns-manager", "", false},
		{"another trust domain", system + "dns-manager", "spiffe://example.com/ns/gameplane-system/part/dns-hub", false},
		{"the hub refuses another part", system + "dns-hub", system + "dns-hub", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			managerCert, managerKey := ca.issue(t, t.TempDir(), tc.manager)
			hubCert, hubKey := ca.issue(t, t.TempDir(), tc.hub)
			err := callManager(t, serveManager(t, managerCert, managerKey, ca.file), hubCert, hubKey, ca.file)
			if (err == nil) != tc.want {
				t.Fatalf("accepted = %t, want %t (%v)", err == nil, tc.want, err)
			}
		})
	}
}

// Both sides take a renewed certificate and a new CA from the files without a
// restart, and keep no old trust.
func TestHubAndManagerReloadTheirFiles(t *testing.T) {
	first, second := newIdentityCA(t), newIdentityCA(t)
	managerDir, hubDir := t.TempDir(), t.TempDir()
	managerCA, hubCA := filepath.Join(managerDir, "ca.crt"), filepath.Join(hubDir, "ca.crt")
	give := func(ca identityCA, dir, caFile, role string) (string, string) {
		writePEM(t, caFile, "CERTIFICATE", ca.cert.Raw)
		return ca.issue(t, dir, system+role)
	}
	managerCert, managerKey := give(first, managerDir, managerCA, "dns-manager")
	hubCert, hubKey := give(first, hubDir, hubCA, "dns-hub")
	target := serveManager(t, managerCert, managerKey, managerCA)
	if err := callManager(t, target, hubCert, hubKey, hubCA); err != nil {
		t.Fatalf("first CA: %v", err)
	}
	give(second, managerDir, managerCA, "dns-manager")
	if err := callManager(t, target, hubCert, hubKey, hubCA); err == nil {
		t.Fatal("the hub trusted a manager of a CA it does not know")
	}
	give(second, hubDir, hubCA, "dns-hub")
	if err := callManager(t, target, hubCert, hubKey, hubCA); err != nil {
		t.Fatalf("second CA: %v", err)
	}
}

func TestDialTLS_RefusesBadInput(t *testing.T) {
	ca := newIdentityCA(t)
	certFile, keyFile := ca.issue(t, t.TempDir(), system+"dns-hub")
	if _, err := DialTLS(certFile, keyFile, ca.file, time.Second)(context.Background(), "tcp", "no-port"); err == nil {
		t.Error("an address without a port was accepted")
	}
	if _, err := DialTLS(certFile, keyFile, filepath.Join(t.TempDir(), "missing"), time.Second)(context.Background(), "tcp", "127.0.0.1:1"); err == nil {
		t.Error("a missing CA file was accepted")
	}
}

func TestVerifyConnection_NeedsAPeerCertificate(t *testing.T) {
	ca := newIdentityCA(t)
	certFile, keyFile := ca.issue(t, t.TempDir(), system+"dns-hub")
	config, err := TLSConfigClient(certFile, keyFile, ca.file, "gameplane-dns-ovh")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("a connection without a certificate was accepted")
	}
}
