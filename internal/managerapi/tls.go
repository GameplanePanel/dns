package managerapi

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// TLSConfigServer returns the manager's TLS configuration (research R9): TLS 1.3
// only, a client certificate required and verified against caFile, and the
// verified client certificate's common name must equal allowedClientCN (the
// hub). Any other client, even one signed by the same CA, is rejected.
func TLSConfigServer(certFile, keyFile, caFile, allowedClientCN string) (*tls.Config, error) {
	if allowedClientCN == "" {
		return nil, errors.New("managerapi: allowed client common name is required")
	}
	cert, pool, err := loadIdentity(certFile, keyFile, caFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		// VerifyConnection runs after chain verification on full and resumed
		// handshakes, so the CN check cannot be skipped by resumption.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("managerapi: client presented no certificate")
			}
			if cn := cs.PeerCertificates[0].Subject.CommonName; cn != allowedClientCN {
				return fmt.Errorf("managerapi: client certificate common name %q is not allowed", cn)
			}
			return nil
		},
	}, nil
}

// TLSConfigClient returns the hub's TLS configuration for calling a manager:
// TLS 1.3 only, its own client certificate, the manager certificate verified
// against caFile, and serverName checked against the manager certificate.
func TLSConfigClient(certFile, keyFile, caFile, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("managerapi: server name is required")
	}
	cert, pool, err := loadIdentity(certFile, keyFile, caFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
	}, nil
}

func loadIdentity(certFile, keyFile, caFile string) (tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("managerapi: load key pair: %w", err)
	}
	caPEM, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("managerapi: read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return tls.Certificate{}, nil, errors.New("managerapi: CA file holds no PEM certificates")
	}
	return cert, pool, nil
}
