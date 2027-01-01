package managerapi

import (
	"crypto/tls"
	"errors"
	"fmt"
)

// ConfigureMetrics makes config serve the hub's metrics over TLS 1.3 to one
// caller: the part whose certificate names it as the monitoring of this
// install. The files are read again for every connection, so a renewed
// certificate needs no restart, and a missing one fails the handshake.
// onRefused is told about every refused caller, to log and count it.
func ConfigureMetrics(config *tls.Config, certFile, keyFile, caFile string, onRefused func(reason, caller string)) {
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
			ClientAuth:             tls.RequestClientCert,
			SessionTicketsDisabled: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				reason, caller := refusal(cs.PeerCertificates, pool)
				if reason == "" {
					return nil
				}
				onRefused(reason, caller)
				return fmt.Errorf("managerapi: the caller %q may not read the metrics: %s", caller, reason)
			},
		}, nil
	}
}
