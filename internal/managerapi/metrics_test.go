package managerapi

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestMetricsNeedTheMonitoringCertificate(t *testing.T) {
	ca, other := newIdentityCA(t), newIdentityCA(t)
	certFile, keyFile := ca.issue(t, t.TempDir(), system+"dns-hub")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	ConfigureMetrics(srv.TLS, certFile, keyFile, ca.file)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	trusted := x509.NewCertPool()
	trusted.AddCert(ca.cert)
	scrape := func(certs ...tls.Certificate) error {
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: trusted, Certificates: certs},
		}}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}
	as := func(issuer identityCA, identity string) tls.Certificate {
		cert, err := tls.LoadX509KeyPair(issuer.issue(t, t.TempDir(), identity))
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}

	if err := scrape(as(ca, system+"monitoring")); err != nil {
		t.Errorf("the monitoring certificate was refused: %v", err)
	}
	if err := scrape(); err == nil {
		t.Error("a caller without a certificate was let in")
	}
	for name, cert := range map[string]tls.Certificate{
		"another part": as(ca, system+"dns-manager"), "no identity": as(ca, ""), "another install": as(other, system+"monitoring"),
	} {
		if err := scrape(cert); err == nil {
			t.Errorf("%s was let in", name)
		}
	}
}

func TestMetricsWithoutAReadableCertificate(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "tls.crt")
	config := &tls.Config{MinVersion: tls.VersionTLS13}
	ConfigureMetrics(config, missing, missing, missing)
	if _, err := config.GetConfigForClient(nil); err == nil {
		t.Error("a missing certificate did not fail the handshake")
	}
	if _, err := config.GetCertificate(nil); err == nil {
		t.Error("a certificate was served without the caller check")
	}
}
