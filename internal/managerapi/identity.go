package managerapi

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
)

// Gameplane gives each of its parts a certificate that names the part in one
// URI, spiffe://gameplane.internal/ns/<namespace>/part/<role>. This is the
// reading half of Gameplane's pki module, which this repository does not
// import.
const (
	identityScheme = "spiffe"
	identityHost   = "gameplane.internal"

	roleHub        = "dns-hub"
	roleManager    = "dns-manager"
	roleMonitoring = "monitoring"
)

var errNoIdentity = errors.New("managerapi: certificate carries no Gameplane identity")

// roleOf returns the role a certificate names.
func roleOf(cert *x509.Certificate) (string, error) {
	if cert == nil || len(cert.URIs) != 1 {
		return "", errNoIdentity
	}
	uri := cert.URIs[0]
	if uri.Scheme != identityScheme || uri.Host != identityHost || uri.User != nil || uri.RawQuery != "" || uri.Fragment != "" {
		return "", errNoIdentity
	}
	path := strings.Split(uri.Path, "/")
	if len(path) != 5 || path[1] != "ns" || path[2] == "" || path[3] != "part" || path[4] == "" {
		return "", errNoIdentity
	}
	return path[4], nil
}

// named reports whether a certificate names its part. One from the chart's own
// DNS CA of an older Gameplane release does not.
func named(cert tls.Certificate) bool {
	_, err := roleOf(cert.Leaf)
	return err == nil
}

func checkRole(cert *x509.Certificate, want string) error {
	role, err := roleOf(cert)
	if err != nil {
		return err
	}
	if role != want {
		return fmt.Errorf("managerapi: the other side is the part %q, want %q", role, want)
	}
	return nil
}
