// Package rfc2136 is the RFC 2136 dynamic update provider (BIND, PowerDNS, Knot,
// Technitium and others) built on github.com/libdns/rfc2136. Reads are an AXFR
// of the zone, so the TSIG key must be allowed to transfer the zone.
package rfc2136

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/libdns/libdns"
	librfc "github.com/libdns/rfc2136"
	"github.com/miekg/dns"
)

// Keys of the credentials Secret (research R3).
const (
	KeyServer        = "server"
	KeyTSIGName      = "tsigName"
	KeyTSIGAlgorithm = "tsigAlgorithm"
	KeyTSIGSecret    = "tsigSecret"

	defaultPort = "53"
)

// algorithms are the TSIG algorithms accepted in tsigAlgorithm (HMAC-SHA2 only).
var algorithms = map[string]bool{"hmac-sha256": true, "hmac-sha384": true, "hmac-sha512": true}

// Client is a providers.Provider for one zone on an RFC 2136 server.
type Client struct {
	origin string
	p      *librfc.Provider
}

var _ providers.Provider = (*Client)(nil)

// New builds the Client for the zone origin (FQDN) from the credentials Secret
// data. Errors name the missing key, never its value.
func New(origin string, creds map[string][]byte) (*Client, error) {
	origin = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(origin)), ".")
	if origin == "" {
		return nil, errors.New("rfc2136: zone origin is empty")
	}
	var missing []string
	server := strings.TrimSpace(string(creds[KeyServer]))
	keyName := strings.TrimSuffix(strings.TrimSpace(string(creds[KeyTSIGName])), ".")
	alg := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(string(creds[KeyTSIGAlgorithm])), "."))
	secret := strings.TrimSpace(string(creds[KeyTSIGSecret]))
	if server == "" {
		missing = append(missing, KeyServer)
	}
	if keyName == "" {
		missing = append(missing, KeyTSIGName)
	}
	if secret == "" {
		missing = append(missing, KeyTSIGSecret)
	}
	if !algorithms[alg] {
		missing = append(missing, KeyTSIGAlgorithm+" (hmac-sha256, hmac-sha384 or hmac-sha512)")
	}
	if len(missing) > 0 {
		return nil, credentialsError("credentials secret has missing or invalid keys: " + strings.Join(missing, ", "))
	}
	if _, err := base64.StdEncoding.DecodeString(secret); err != nil {
		return nil, credentialsError(KeyTSIGSecret + " is not base64")
	}
	return &Client{
		origin: origin,
		p: &librfc.Provider{
			KeyName: keyName,
			KeyAlg:  alg,
			Key:     secret,
			Server:  serverAddress(server),
		},
	}, nil
}

// Origin implements providers.Provider.
func (c *Client) Origin() string { return c.origin }

// GetRecords implements providers.Provider with one AXFR of the zone.
func (c *Client) GetRecords(ctx context.Context) ([]managerapi.Record, error) {
	recs, err := c.p.GetRecords(ctx, c.origin)
	if err != nil {
		return nil, classify(err)
	}
	type setID struct{ name, typ string }
	var order []setID
	sets := map[setID]*managerapi.Record{}
	for _, rec := range recs {
		rr := rec.RR()
		id := setID{name: strings.ToLower(libdns.AbsoluteName(rr.Name, c.origin)), typ: strings.ToUpper(rr.Type)}
		id.name = strings.TrimSuffix(id.name, ".")
		set, ok := sets[id]
		if !ok {
			set = &managerapi.Record{Name: id.name, Type: id.typ, TTL: int(rr.TTL / time.Second)}
			sets[id] = set
			order = append(order, id)
		}
		set.Values = append(set.Values, rr.Data)
	}
	out := make([]managerapi.Record, 0, len(order))
	for _, id := range order {
		out = append(out, *sets[id])
	}
	return out, nil
}

// PutRecords implements providers.Provider: each named set is replaced in one UPDATE.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	var recs []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			return fmt.Errorf("rfc2136: record %s %s has no values", r.Name, r.Type)
		}
		for _, v := range r.Values {
			recs = append(recs, c.rr(r, v))
		}
	}
	if _, err := c.p.SetRecords(ctx, c.origin, recs); err != nil {
		return classify(err)
	}
	return nil
}

// DeleteRecords implements providers.Provider. A record without values removes its whole set.
func (c *Client) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	var recs []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			recs = append(recs, c.rr(r, ""))
			continue
		}
		for _, v := range r.Values {
			recs = append(recs, c.rr(r, v))
		}
	}
	if _, err := c.p.DeleteRecords(ctx, c.origin, recs); err != nil {
		return classify(err)
	}
	return nil
}

func (c *Client) rr(r managerapi.Record, data string) libdns.RR {
	return libdns.RR{
		Name: libdns.RelativeName(r.Name, c.origin),
		TTL:  time.Duration(r.TTL) * time.Second,
		Type: strings.ToUpper(r.Type),
		Data: data,
	}
}

// serverAddress adds the DNS port when the server is given without one.
func serverAddress(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(strings.Trim(server, "[]"), defaultPort)
}

var rcodePattern = regexp.MustCompile(`dns response error code "([A-Z0-9]+)"`)

// classify maps library and transport errors to protocol codes. Messages never
// include the TSIG secret.
func classify(err error) error {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me
	}
	if errors.Is(err, dns.ErrSig) || errors.Is(err, dns.ErrKeyAlg) || errors.Is(err, dns.ErrSecret) {
		return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the TSIG key was rejected"}
	}
	if m := rcodePattern.FindStringSubmatch(err.Error()); m != nil {
		switch m[1] {
		case "NOTAUTH":
			return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the server rejected the TSIG key"}
		case "REFUSED":
			return &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the server refused the update"}
		case "NOTZONE":
			return &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "the server does not serve this zone"}
		}
		return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the server returned RCODE " + m[1]}
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "DNS request to the server failed"}
}

func credentialsError(msg string) error {
	return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: msg}
}
