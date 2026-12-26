package managerapi

import (
	"crypto/tls"
	"errors"
)

// ConfigureMetrics makes config serve the hub's metrics over TLS 1.3 to one
// caller: the part whose certificate names it as the monitoring of this
// install. The files are read again for every connection, so a renewed
// certificate needs no restart, and a missing one fails the handshake.
func ConfigureMetrics(config *tls.Config, certFile, keyFile, caFile string) {
	config.MinVersion = tls.VersionTLS13
	config.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, errors.New("managerapi: no certificate was chosen for this connection")
	}
	config.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cert, pool, err := loadIdentity(certFile, keyFile, caFile)
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			MinVersion:             tls.VersionTLS13,
			NextProtos:             []string{"h2", "http/1.1"},
			Certificates:           []tls.Certificate{cert},
			ClientCAs:              pool,
			ClientAuth:             tls.RequireAndVerifyClientCert,
			SessionTicketsDisabled: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("managerapi: client presented no certificate")
				}
				return checkRole(cs.PeerCertificates[0], roleMonitoring)
			},
		}, nil
	}
}
