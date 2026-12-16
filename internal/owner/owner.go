// Package owner encodes and parses the ownership marker of spec 046 (research
// R6). Every record Gameplane creates has a companion TXT record at
// MarkerName(record name) whose value is a Marker. A record counts as
// Gameplane's only when its marker exists and names this cluster and server.
//
// One record name can hold several record types (for example an A and an AAAA
// record for the same host). The marker TXT record at that name therefore
// carries one value per owned type, and each value is parsed on its own: after
// a hand-over within the cluster, the A and the AAAA record of one name can
// belong to different servers.
package owner

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInvalid is wrapped by every parse error.
var ErrInvalid = errors.New("invalid ownership marker")

const (
	markerPrefix  = "_gameplane-owner."
	markerVersion = "1"
	maxIdentLen   = 253
)

// Marker is the decoded ownership value of one record type.
type Marker struct {
	Cluster   string
	Namespace string
	Name      string
	Type      string
}

// MarkerName returns the name of the TXT record that holds the marker of
// recordName, for example "_gameplane-owner.play.example.com".
func MarkerName(recordName string) string {
	return markerPrefix + recordName
}

// String returns the wire form "v=1;cluster=<id>;ref=<namespace>/<name>;type=<type>".
func (m Marker) String() string {
	return "v=" + markerVersion +
		";cluster=" + m.Cluster +
		";ref=" + m.Namespace + "/" + m.Name +
		";type=" + m.Type
}

// Parse decodes one marker value. The format is strict: exactly four fields in
// this order, version 1, identifiers limited to letters, digits, '.', '-' and
// '_', a ref with one namespace and one name, and a type of A, AAAA or SRV.
func Parse(s string) (Marker, error) {
	parts := strings.Split(s, ";")
	if len(parts) != 4 {
		return Marker{}, invalid("expected 4 fields, found %d", len(parts))
	}

	version, err := field(parts[0], "v")
	if err != nil {
		return Marker{}, err
	}
	if version != markerVersion {
		return Marker{}, invalid("unknown version %q", version)
	}

	cluster, err := field(parts[1], "cluster")
	if err != nil {
		return Marker{}, err
	}
	if !validIdent(cluster) {
		return Marker{}, invalid("bad cluster %q", cluster)
	}

	ref, err := field(parts[2], "ref")
	if err != nil {
		return Marker{}, err
	}
	namespace, name, ok := strings.Cut(ref, "/")
	if !ok || !validIdent(namespace) || !validIdent(name) {
		return Marker{}, invalid("bad ref %q", ref)
	}

	recordType, err := field(parts[3], "type")
	if err != nil {
		return Marker{}, err
	}
	if !validType(recordType) {
		return Marker{}, invalid("unsupported type %q", recordType)
	}

	return Marker{Cluster: cluster, Namespace: namespace, Name: name, Type: recordType}, nil
}

func field(part, key string) (string, error) {
	value, ok := strings.CutPrefix(part, key+"=")
	if !ok {
		return "", invalid("expected field %q, found %q", key, part)
	}
	return value, nil
}

func validType(t string) bool {
	switch t {
	case "A", "AAAA", "SRV":
		return true
	default:
		return false
	}
}

func validIdent(s string) bool {
	if s == "" || len(s) > maxIdentLen {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}
