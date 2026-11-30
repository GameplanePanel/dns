package rfc2136

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/miekg/dns"
)

const (
	testKeyName = "gp-key."
	testOrigin  = "example.test"
)

var testSecret = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// memServer is an in-process authoritative server that accepts TSIG-signed
// UPDATE messages and answers AXFR from memory.
type memServer struct {
	mu   sync.Mutex
	sets map[string][]dns.RR // key: lower-case name + " " + type
}

func (s *memServer) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	if r.IsTsig() == nil || w.TsigStatus() != nil {
		refuse(w, r, dns.RcodeNotAuth)
		return
	}
	switch {
	case r.Opcode == dns.OpcodeUpdate:
		s.update(w, r)
	case len(r.Question) == 1 && r.Question[0].Qtype == dns.TypeAXFR:
		s.axfr(w, r)
	default:
		refuse(w, r, dns.RcodeRefused)
	}
}

func refuse(w dns.ResponseWriter, r *dns.Msg, rcode int) {
	m := new(dns.Msg)
	m.SetRcode(r, rcode)
	_ = w.WriteMsg(m)
}

func setKeyOf(rr dns.RR) string {
	h := rr.Header()
	return strings.ToLower(strings.TrimSuffix(h.Name, ".")) + " " + dns.TypeToString[h.Rrtype]
}

// dataOf returns the RDATA text of rr, without its header.
func dataOf(rr dns.RR) string {
	parts := strings.SplitN(rr.String(), "\t", 5)
	if len(parts) == 5 {
		return parts[4]
	}
	return rr.String()
}

func (s *memServer) update(w dns.ResponseWriter, r *dns.Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rr := range r.Ns {
		h := rr.Header()
		name := strings.ToLower(strings.TrimSuffix(h.Name, "."))
		switch h.Class {
		case dns.ClassANY:
			if h.Rrtype == dns.TypeANY {
				for k := range s.sets {
					if strings.HasPrefix(k, name+" ") {
						delete(s.sets, k)
					}
				}
			} else {
				delete(s.sets, setKeyOf(rr))
			}
		case dns.ClassNONE:
			k := setKeyOf(rr)
			var kept []dns.RR
			for _, have := range s.sets[k] {
				if dataOf(have) != dataOf(rr) {
					kept = append(kept, have)
				}
			}
			if len(kept) == 0 {
				delete(s.sets, k)
			} else {
				s.sets[k] = kept
			}
		case dns.ClassINET:
			s.sets[setKeyOf(rr)] = append(s.sets[setKeyOf(rr)], dns.Copy(rr))
		}
	}
	m := new(dns.Msg)
	m.SetReply(r)
	_ = w.WriteMsg(m)
}

func (s *memServer) axfr(w dns.ResponseWriter, r *dns.Msg) {
	soa := &dns.SOA{
		Hdr:     dns.RR_Header{Name: testOrigin + ".", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 300},
		Ns:      "ns1." + testOrigin + ".",
		Mbox:    "hostmaster." + testOrigin + ".",
		Serial:  1,
		Refresh: 3600, Retry: 600, Expire: 86400, Minttl: 300,
	}
	rrs := []dns.RR{soa}
	s.mu.Lock()
	for _, set := range s.sets {
		rrs = append(rrs, set...)
	}
	s.mu.Unlock()
	rrs = append(rrs, soa)

	ch := make(chan *dns.Envelope, 1)
	ch <- &dns.Envelope{RR: rrs}
	close(ch)
	tr := new(dns.Transfer)
	_ = tr.Out(w, r, ch)
}

// startServer serves memServer over TCP on a loopback port and returns its address.
func startServer(t *testing.T, secret string) (string, *memServer) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ms := &memServer{sets: map[string][]dns.RR{}}
	started := make(chan struct{})
	srv := &dns.Server{
		Listener:          ln,
		Handler:           ms,
		TsigSecret:        map[string]string{testKeyName: secret},
		NotifyStartedFunc: func() { close(started) },
		MsgAcceptFunc:     func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept },
	}
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return ln.Addr().String(), ms
}

func credsFor(server, secret string) map[string][]byte {
	return map[string][]byte{
		KeyServer:        []byte(server),
		KeyTSIGName:      []byte("gp-key"),
		KeyTSIGAlgorithm: []byte("hmac-sha256"),
		KeyTSIGSecret:    []byte(secret),
	}
}

func TestPutGetDeleteRoundTrip(t *testing.T) {
	ctx := context.Background()
	addr, _ := startServer(t, testSecret)
	c, err := New(testOrigin, credsFor(addr, testSecret))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	put := []managerapi.Record{
		{Name: "play.example.test", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}},
		{Name: "_gameplane-owner.play.example.test", Type: "TXT", TTL: 300, Values: []string{"v=1;cluster=c;ref=games/mc;type=A"}},
	}
	if err := c.PutRecords(ctx, put); err != nil {
		t.Fatalf("PutRecords: %v", err)
	}

	all, err := c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	var gotA, gotTXT bool
	for _, r := range all {
		if r.Name == "play.example.test" && r.Type == "A" && len(r.Values) == 1 && r.Values[0] == "198.51.100.7" && r.TTL == 300 {
			gotA = true
		}
		if r.Name == "_gameplane-owner.play.example.test" && r.Type == "TXT" && len(r.Values) == 1 {
			gotTXT = true
		}
	}
	if !gotA || !gotTXT {
		t.Fatalf("GetRecords = %+v, want the A record and its marker", all)
	}

	if err := c.DeleteRecords(ctx, []managerapi.Record{{Name: "play.example.test", Type: "A"}}); err != nil {
		t.Fatalf("DeleteRecords: %v", err)
	}
	all, err = c.GetRecords(ctx)
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	for _, r := range all {
		if r.Name == "play.example.test" && r.Type == "A" {
			t.Fatalf("A record still present after delete: %+v", r)
		}
	}
}

func TestWrongSecretIsRejectedAndWritesNothing(t *testing.T) {
	ctx := context.Background()
	other := base64.StdEncoding.EncodeToString([]byte("ffffffffffffffffffffffffffffffff"))
	addr, ms := startServer(t, testSecret)
	c, err := New(testOrigin, credsFor(addr, other))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = c.PutRecords(ctx, []managerapi.Record{{Name: "play.example.test", Type: "A", TTL: 300, Values: []string{"198.51.100.7"}}})
	if err == nil {
		t.Fatal("PutRecords with wrong secret succeeded")
	}
	var me *managerapi.Error
	if !errors.As(err, &me) {
		t.Fatalf("error %v is not *managerapi.Error", err)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.sets) != 0 {
		t.Fatalf("server stored records despite wrong key: %+v", ms.sets)
	}
}

func TestNewRejectsIncompleteCredentials(t *testing.T) {
	_, err := New(testOrigin, map[string][]byte{KeyServer: []byte("127.0.0.1")})
	var me *managerapi.Error
	if !errors.As(err, &me) || me.Code != managerapi.CodeCredentialsRejected {
		t.Fatalf("New with missing keys = %v, want credentials_rejected", err)
	}
	if strings.Contains(me.Message, "gp-key") {
		t.Fatalf("message leaks secret-adjacent detail: %q", me.Message)
	}
}

func TestServerAddressAddsDefaultPort(t *testing.T) {
	cases := map[string]string{
		"ns1.example.net":  "ns1.example.net:53",
		"192.0.2.10":       "192.0.2.10:53",
		"192.0.2.10:5353":  "192.0.2.10:5353",
		"[2001:db8::1]":    "[2001:db8::1]:53",
		"2001:db8::1":      "[2001:db8::1]:53",
		"[2001:db8::1]:53": "[2001:db8::1]:53",
	}
	for in, want := range cases {
		if got := serverAddress(in); got != want {
			t.Errorf("serverAddress(%q) = %q, want %q", in, got, want)
		}
	}
}
