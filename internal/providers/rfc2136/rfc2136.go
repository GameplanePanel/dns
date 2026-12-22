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
	"strconv"
	"strings"
	"time"

	"github.com/libdns/libdns"
	librfc "github.com/libdns/rfc2136"
	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/dnsname"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
	"github.com/GameplanePanel/gameplane/dns/internal/providers/rrset"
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
	origin = dnsname.Canonical(origin)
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
		return nil, providers.CredentialsError("credentials secret has missing or invalid keys: " + strings.Join(missing, ", "))
	}
	if _, err := base64.StdEncoding.DecodeString(secret); err != nil {
		return nil, providers.CredentialsError(KeyTSIGSecret + " is not base64")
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
		return nil, classifyRead(err)
	}
	return rrset.Group(recs, c.origin, nil)
}

// PutRecords implements providers.Provider: each named set is replaced in one UPDATE.
func (c *Client) PutRecords(ctx context.Context, records []managerapi.Record) error {
	recs, err := c.rrs(records, false)
	if err != nil {
		return err
	}
	if _, err := c.p.SetRecords(ctx, c.origin, recs); err != nil {
		return classify(err)
	}
	return nil
}

// DeleteRecords implements providers.Provider. A record without values removes its whole set.
func (c *Client) DeleteRecords(ctx context.Context, records []managerapi.Record) error {
	recs, err := c.rrs(records, true)
	if err != nil {
		return err
	}
	if _, err := c.p.DeleteRecords(ctx, c.origin, recs); err != nil {
		return classify(err)
	}
	return nil
}

// rr converts one value of a record set into the library's form. A name
// outside the zone is an invalid request, because libdns.RelativeName would
// pass it through unchanged and the server would read it under the zone.
func (c *Client) rr(r managerapi.Record, data string) (libdns.RR, error) {
	name := dnsname.Canonical(r.Name)
	if name != c.origin && !strings.HasSuffix(name, "."+c.origin) {
		return libdns.RR{}, &managerapi.Error{Code: managerapi.CodeInvalidRequest, Message: "record name is outside the zone"}
	}
	return libdns.RR{
		Name: libdns.RelativeName(name, c.origin),
		TTL:  time.Duration(r.TTL) * time.Second,
		Type: strings.ToUpper(r.Type),
		Data: data,
	}, nil
}

// rrs converts records to the library's form: one RR per value, or one RR
// without data for a record without values (a whole-set delete when
// wholeSet is true).
func (c *Client) rrs(records []managerapi.Record, wholeSet bool) ([]libdns.Record, error) {
	var out []libdns.Record
	for _, r := range records {
		if len(r.Values) == 0 {
			if !wholeSet {
				return nil, fmt.Errorf("rfc2136: record %s %s has no values", r.Name, r.Type)
			}
			rr, err := c.rr(r, "")
			if err != nil {
				return nil, err
			}
			out = append(out, rr)
			continue
		}
		for _, v := range r.Values {
			rr, err := c.rr(r, v)
			if err != nil {
				return nil, err
			}
			out = append(out, rr)
		}
	}
	return out, nil
}

// serverAddress adds the DNS port when the server is given without one.
func serverAddress(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(strings.Trim(server, "[]"), defaultPort)
}

var rcodePattern = regexp.MustCompile(`dns response error code "([A-Z0-9]+)"`)

// xfrRcodePattern matches the error of a zone transfer the server answered with
// an error code. The DNS library gives that code only in the error's text.
var xfrRcodePattern = regexp.MustCompile(`bad xfr rcode: ([0-9]+)`)

// classifyRead is classify for a zone transfer. A refused transfer gets its own
// message, because the key may still be allowed to update the zone.
func classifyRead(err error) error {
	m := xfrRcodePattern.FindStringSubmatch(err.Error())
	if m == nil {
		return classify(err)
	}
	if rcode, aerr := strconv.Atoi(m[1]); aerr == nil {
		if rcode == dns.RcodeRefused {
			return &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the server refused the zone transfer; allow the TSIG key to transfer the zone"}
		}
		if name, known := dns.RcodeToString[rcode]; known {
			return rcodeError(name)
		}
	}
	return rcodeError(m[1])
}

// classify maps library and transport errors to protocol codes. Messages never
// include the TSIG secret.
func classify(err error) error {
	var me *managerapi.Error
	if errors.As(err, &me) {
		return me
	}
	if errors.Is(err, dns.ErrSig) || errors.Is(err, dns.ErrKeyAlg) || errors.Is(err, dns.ErrSecret) ||
		errors.Is(err, dns.ErrAuth) {
		return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the TSIG key was rejected"}
	}
	if m := rcodePattern.FindStringSubmatch(err.Error()); m != nil {
		return rcodeError(m[1])
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "DNS request to the server failed"}
}

// rcodeError maps the name of a DNS response code to a protocol error.
func rcodeError(rcode string) error {
	switch rcode {
	case "NOTAUTH":
		return &managerapi.Error{Code: managerapi.CodeCredentialsRejected, Message: "the server rejected the TSIG key"}
	case "REFUSED":
		return &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the server refused the update"}
	case "NOTZONE":
		return &managerapi.Error{Code: managerapi.CodeZoneNotFound, Message: "the server does not serve this zone"}
	}
	return &managerapi.Error{Code: managerapi.CodeProviderError, Message: "the server returned RCODE " + rcode}
}
