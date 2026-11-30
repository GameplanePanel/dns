package zone

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/providers"
)

const (
	testApex      = "example.net"
	testNamespace = "dns"
	testSecretRef = "tsig-secondary"
	testKeyName   = "xfr-key.example.net."
)

// testSecret is the base64 secret of the test key.
var testSecret = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// fixture is a zone manager wired to a fake cluster, with the DNS server on loopback.
type fixture struct {
	t       *testing.T
	client  client.Client
	store   *Store
	keys    *Keyring
	notify  *Notifier
	manager *Manager
	addr    string
}

// tsigSecretObject returns a labelled TSIG Secret for the test key.
func tsigSecretObject(name, keyName, secret string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{providers.ProviderLabel: TSIGLabelValue},
		},
		Data: map[string][]byte{
			"name":      []byte(keyName),
			"algorithm": []byte("hmac-sha256"),
			"secret":    []byte(secret),
		},
	}
}

// hostedZoneObject returns a hosted DNSZone whose one secondary is allowed from cidr.
func hostedZoneObject(cidr string) *crd.DNSZone {
	return &crd.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "example-net"},
		Spec: crd.DNSZoneSpec{
			Zone: testApex,
			Kind: crd.ZoneKindHosted,
			Hosted: &crd.HostedSpec{
				SOA:         crd.SOASpec{MName: "ns1.example.net", RName: "hostmaster.example.net", Refresh: 3600, Retry: 600, Expire: 1209600, Minimum: 300},
				Nameservers: []string{"ns1.example.net"},
				Secondaries: []crd.SecondarySpec{{Address: cidr, TSIGSecretRef: testSecretRef}},
			},
		},
	}
}

// testContent returns zone content at serial with one A record.
func testContent(serial uint32, addr string) managerapi.HostedZone {
	return managerapi.HostedZone{
		Serial: serial,
		SOA:    managerapi.SOA{MName: "ns1.example.net", RName: "hostmaster.example.net", Refresh: 3600, Retry: 600, Expire: 1209600, Minimum: 300},
		NS:     []string{"ns1.example.net"},
		Records: []managerapi.Record{
			{Name: "mc.example.net", Type: "A", TTL: 300, Values: []string{addr}},
		},
	}
}

// newFixture starts the server on a free loopback port. The zone defined in
// the fake cluster allows secondaries inside cidr. The store holds content.
func newFixture(t *testing.T, cidr string, content *managerapi.HostedZone) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(hostedZoneObject(cidr), tsigSecretObject(testSecretRef, testKeyName, testSecret)).
		Build()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(discard{}, nil))

	f := &fixture{t: t, client: c, store: NewStore(), keys: NewKeyring()}
	zones, err := listHosted(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.keys.Refresh(ctx, c, testNamespace, zones); err != nil {
		t.Fatal(err)
	}
	if content != nil {
		if _, err := f.store.Put(testApex, *content); err != nil {
			t.Fatal(err)
		}
	}
	f.notify = NewNotifier(ctx, c, f.keys, log)
	f.manager = NewManager(c, f.store, f.notify, "test", log)

	f.addr = freeLoopbackAddr(t)
	server := NewServer(c, f.store, f.keys, log)
	go func() { _ = server.Serve(ctx, f.addr) }()
	f.waitReady()
	return f
}

// waitReady polls the server until it answers any query over UDP.
func (f *fixture) waitReady() {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m := new(dns.Msg)
		m.SetQuestion("mc.example.net.", dns.TypeA)
		if _, _, err := (&dns.Client{Net: "udp", Timeout: 200 * time.Millisecond}).Exchange(m, f.addr); err == nil {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatal("zone DNS server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// transfer runs an AXFR or IXFR over TCP. secret signs the request with keyName.
// It returns the RRs or the first error.
func (f *fixture) transfer(qtype uint16, serial uint32, keyName, secret string) ([]dns.RR, error) {
	f.t.Helper()
	tr := &dns.Transfer{}
	if keyName != "" {
		tr.TsigSecret = map[string]string{keyName: secret}
	}
	m := new(dns.Msg)
	if qtype == dns.TypeIXFR {
		m.SetIxfr(testApex+".", serial, "ns1.example.net.", "hostmaster.example.net.")
	} else {
		m.SetAxfr(testApex + ".")
	}
	if keyName != "" {
		m.SetTsig(keyName, dns.HmacSHA256, 300, time.Now().Unix())
	}
	ch, err := tr.In(m, f.addr)
	if err != nil {
		return nil, err
	}
	var out []dns.RR
	for env := range ch {
		if env.Error != nil {
			return nil, env.Error
		}
		out = append(out, env.RR...)
	}
	return out, nil
}

// exchange sends one query over UDP, optionally signed.
func (f *fixture) exchange(qname string, qtype uint16, keyName, secret string) (*dns.Msg, error) {
	f.t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(qname, qtype)
	c := &dns.Client{Net: "udp", Timeout: 2 * time.Second}
	if keyName != "" {
		c.TsigSecret = map[string]string{keyName: secret}
		m.SetTsig(keyName, dns.HmacSHA256, 300, time.Now().Unix())
	}
	r, _, err := c.Exchange(m, f.addr)
	return r, err
}

// freeLoopbackAddr returns an unused 127.0.0.1 address with a port free for both UDP and TCP.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	for i := 0; i < 20; i++ {
		pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := pc.LocalAddr().String()
		_ = pc.Close()
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err != nil {
			continue
		}
		_ = ln.Close()
		return addr
	}
	t.Fatal("no free loopback port")
	return ""
}

// portOf returns the port part of addr.
func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// rrTypes lists the types of rrs for easy assertions, e.g. "SOA A SOA".
func rrTypes(rrs []dns.RR) string {
	names := make([]string, 0, len(rrs))
	for _, rr := range rrs {
		names = append(names, dns.TypeToString[rr.Header().Rrtype])
	}
	return strings.Join(names, " ")
}

// discard is an io.Writer that drops everything, for quiet test loggers.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
