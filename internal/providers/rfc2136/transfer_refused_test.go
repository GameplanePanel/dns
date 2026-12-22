package rfc2136

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// startRcodeServer answers every request with rcode, signed with the key of
// the request as BIND does, and returns the server's address.
func startRcodeServer(t *testing.T, rcode int) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	started := make(chan struct{})
	srv := &dns.Server{
		Listener:          ln,
		TsigSecret:        map[string]string{testKeyName: testSecret},
		NotifyStartedFunc: func() { close(started) },
		MsgAcceptFunc:     func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			m := new(dns.Msg)
			m.SetRcode(r, rcode)
			if ts := r.IsTsig(); ts != nil {
				m.SetTsig(ts.Hdr.Name, ts.Algorithm, ts.Fudge, time.Now().Unix())
			}
			_ = w.WriteMsg(m)
		}),
	}
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return ln.Addr().String()
}

func TestSignedErrorAnswersAreClassified(t *testing.T) {
	cases := []struct {
		name      string
		rcode     int
		want      string
		onRead    string // part of the message of a read
		onUpdates string // part of the message of an update
	}{
		{"refused", dns.RcodeRefused, managerapi.CodeNoWritePermission, "refused the zone transfer", "refused the update"},
		{"notauth", dns.RcodeNotAuth, managerapi.CodeCredentialsRejected, "TSIG key", "TSIG key"},
		{"notzone", dns.RcodeNotZone, managerapi.CodeZoneNotFound, "does not serve this zone", "does not serve this zone"},
		{"servfail", dns.RcodeServerFailure, managerapi.CodeProviderError, "RCODE SERVFAIL", "RCODE SERVFAIL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(testOrigin, credsFor(startRcodeServer(t, tc.rcode), testSecret))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, readErr := c.GetRecords(t.Context())
			assertClassified(t, "read", readErr, tc.want, tc.onRead)
			putErr := c.PutRecords(t.Context(), []managerapi.Record{{Name: "play." + testOrigin, Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}})
			assertClassified(t, "update", putErr, tc.want, tc.onUpdates)
		})
	}
}

func assertClassified(t *testing.T, op string, err error, code, message string) {
	t.Helper()
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != code || !strings.Contains(me.Message, message) {
		t.Errorf("%s error = %v, want %s with %q", op, err, code, message)
	}
}
