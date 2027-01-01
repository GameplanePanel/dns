package managerapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"
)

// TLSConfigServer returns the manager's TLS configuration (research R9): TLS 1.3
// only, a client certificate required and verified against caFile, and the
// client must be the hub. Any other client, even one signed by the same CA, is
// rejected. A manager whose own certificate names its part (see roleOf) knows
// the hub by the part its certificate names; otherwise the hub's common name
// must equal allowedClientCN. The files are read again for every connection, so
// a renewed certificate needs no restart.
func TLSConfigServer(certFile, keyFile, caFile, allowedClientCN string) (*tls.Config, error) {
	config, err := loadServer(certFile, keyFile, caFile, allowedClientCN)
	if err != nil {
		return nil, err
	}
	config.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return loadServer(certFile, keyFile, caFile, allowedClientCN)
	}
	return config, nil
}

func loadServer(certFile, keyFile, caFile, allowedClientCN string) (*tls.Config, error) {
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
		// A resumed session would keep trust that may have changed since.
		SessionTicketsDisabled: true,
		// VerifyConnection runs after chain verification on full and resumed
		// handshakes, so the CN check cannot be skipped by resumption.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("managerapi: client presented no certificate")
			}
			if named(cert) {
				return checkRole(cs.PeerCertificates[0], roleHub)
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
// against caFile, and serverName checked against the manager certificate. A hub
// whose own certificate names its part also requires that the other side's
// names a manager.
func TLSConfigClient(certFile, keyFile, caFile, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("managerapi: server name is required")
	}
	cert, pool, err := loadIdentity(certFile, keyFile, caFile)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
	}
	if named(cert) {
		config.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("managerapi: manager presented no certificate")
			}
			return checkRole(cs.PeerCertificates[0], roleManager)
		}
	}
	return config, nil
}

// DialTLS returns a dial function for http.Transport.DialTLSContext. It reads
// the files again for every connection, so a renewed certificate or CA needs no
// restart.
func DialTLS(certFile, keyFile, caFile string, timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("managerapi: address %q: %w", addr, err)
		}
		config, err := TLSConfigClient(certFile, keyFile, caFile, host)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return (&tls.Dialer{Config: config}).DialContext(ctx, network, addr)
	}
}

// loadIdentity reads the certificate, its key and the trusted CA.
func loadIdentity(certFile, keyFile, caFile string) (tls.Certificate, *x509.CertPool, error) {
	files, err := againIfMissing(func() ([][]byte, error) { return readGeneration(certFile, keyFile, caFile) })
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("managerapi: load key pair and CA: %w", err)
	}
	cert, err := tls.X509KeyPair(files[0], files[1])
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("managerapi: load key pair: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(files[2]) {
		return tls.Certificate{}, nil, errors.New("managerapi: CA file holds no PEM certificates")
	}
	return cert, pool, nil
}

// readGeneration reads the files, those of one folder from one generation of
// it. Kubernetes swaps the "..data" link when a mounted Secret changes;
// following it once per folder keeps a certificate of one generation from
// meeting the key of the next.
func readGeneration(paths ...string) ([][]byte, error) {
	folders := map[string]string{}
	out := make([][]byte, 0, len(paths))
	for _, path := range paths {
		path = filepath.Clean(path)
		dir := filepath.Dir(path)
		folder, ok := folders[dir]
		if !ok {
			folder = dir
			target, err := os.Readlink(filepath.Join(dir, "..data"))
			switch {
			case err == nil:
				folder = filepath.Join(dir, target)
			case !errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("resolve the mounted certificate: %w", err)
			}
			folders[dir] = folder
		}
		data, err := fs.ReadFile(os.DirFS(folder), filepath.Base(path))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		out = append(out, data)
	}
	return out, nil
}
