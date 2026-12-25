package hub

import (
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
	"github.com/GameplanePanel/gameplane/dns/internal/zone"
)

const (
	sharedHostname = "play.example.com"
	sharedSRV      = "_minecraft._tcp.play.example.com"
	sharedAddress  = "203.0.113.7"
)

// srvTaker returns a server in namespace ns that asks for sharedHostname at
// address, with an SRV record to its own port.
func srvTaker(ns, address string) *crd.DNSRecordSet {
	set := gameSet("taker", aRec(sharedHostname, address), srvRec(sharedSRV, "0 0 31000 play.example.com."))
	set.Namespace = ns
	return set
}

// Provider zones: a server of another namespace or cluster gets no SRV record
// under a hostname, even with the same address, as on a NodePort cluster. One
// it published before is removed.
func TestProviderSRVUnderHostnameOfAnotherNamespace(t *testing.T) {
	cases := []struct {
		name, cluster, ns, reason string
		published                 bool
	}{
		{"other namespace", "c1", "victims", "Not published: name owned by server victim", false},
		{"other namespace, published before", "c1", "victims", "Not published: name owned by server victim", true},
		{"other cluster", "c9", "games", "Not published: name owned by server victim in cluster c9", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fm := newFakeManager()
			seedOwned(t, fm, tc.cluster, tc.ns, "victim", testZone, sharedHostname, "A", sharedAddress)
			if tc.published {
				seedOwned(t, fm, "c1", "games", "taker", testZone, sharedSRV, "SRV", "0 0 31000 play.example.com.")
			}
			h, c := newTestHub(t, &testClock{t: base}, map[string]managerapi.Manager{"rfc2136": fm},
				providerZone("example-com", testZone), srvTaker("games", sharedAddress))

			_, err := h.ReconcileRecordSet(ctx, keyFor("games", "taker"))
			mustNoErr(t, err, "reconcile")
			st := statusOf(getSet(t, c, "games", "taker").Status.Records, sharedSRV, "SRV")
			if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != tc.reason {
				t.Fatalf("SRV status = %+v, want reason %q", st, tc.reason)
			}
			if fm.has(testZone, sharedSRV, "SRV") {
				t.Fatal("an SRV record is published under another tenant's hostname")
			}
			if !fm.has(testZone, sharedHostname, "A") {
				t.Fatal("the holder's address record is gone")
			}
		})
	}
}

// Hosted zones apply the rule of provider zones: same namespace, same address.
func TestHostedSRVUnderHostnameOfAnotherServer(t *testing.T) {
	cases := []struct {
		name, holderNS, takerAddress, reason string
	}{
		{"same namespace and address", "games", sharedAddress, ""},
		{"same namespace, other address", "games", "203.0.113.9", "Not published: play.example.com points to server holder's address"},
		{"other namespace, same address", "victims", sharedAddress, "Not published: name owned by server holder"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			z := hostedZone("example-com", hostedApex)
			holder := gameSet("holder", aRec(sharedHostname, sharedAddress))
			holder.Namespace = tc.holderNS
			holder.Status.Records = []crd.RecordStatus{{Name: sharedHostname, Type: "A", Zone: hostedApex, State: crd.RecordStatePublished}}

			recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*holder, *srvTaker("games", tc.takerAddress)}, "gameplane")
			st := statusOf(statuses[keyFor("games", "taker")], sharedSRV, "SRV")
			if tc.reason == "" {
				if st == nil || st.State != crd.RecordStatePublished || len(recs) != 2 {
					t.Fatalf("SRV status = %+v, records = %+v; want it served", st, recs)
				}
				return
			}
			if st == nil || st.State != crd.RecordStateNotPublished || st.Reason != tc.reason {
				t.Fatalf("SRV status = %+v, want reason %q", st, tc.reason)
			}
			if len(recs) != 1 || recs[0].Type != "A" {
				t.Fatalf("records = %+v, want only the holder's address", recs)
			}
		})
	}
}

// A server's SRV record stays when an admin record gives its hostname the same
// address, and goes when the admin record points elsewhere.
func TestHostedSRVUnderAdminHostname(t *testing.T) {
	for address, want := range map[string]string{
		sharedAddress:  "",
		"198.51.100.9": "Not published: name is set by an admin record",
	} {
		z := hostedZone("example-com", hostedApex)
		admin := adminSet("site", hostedApex, aRec(sharedHostname, address))
		_, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*admin, *srvTaker("games", sharedAddress)}, "gameplane")
		st := statusOf(statuses[keyFor("games", "taker")], sharedSRV, "SRV")
		if st == nil || st.Reason != want {
			t.Errorf("admin address %s: SRV status = %+v, want reason %q", address, st, want)
		}
	}
}

// One record the zone manager would refuse is left out with a reason of its
// own, and the rest of the zone is still served.
func TestHostedBadRecordDoesNotStopTheZone(t *testing.T) {
	z := hostedZone("example-com", hostedApex)
	mapped := gameSet("mapped", aRec("mapped.example.com", "::ffff:192.0.2.4"))
	bad := gameSet("bad", aRec("bad.example.com", "2001:db8::1"), srvRec("_minecraft._tcp.bad.example.com", "0 0 25565 bad.example.com."))
	adminBad := adminSet("mail", hostedApex, crd.RecordSpec{Name: "example.com", Type: "MX", TTL: 300, Values: []string{"not-an-mx"}})
	good := gameSet("good", aRec("good.example.com", "203.0.113.1"))

	recs, statuses := buildHosted(z, []crd.DNSZone{*z}, []crd.DNSRecordSet{*mapped, *bad, *adminBad, *good}, "gameplane")
	if len(recs) != 2 || recs[0].Name != "good.example.com" || recs[1].Values[0] != "192.0.2.4" {
		t.Fatalf("hosted records = %+v, want good and mapped", recs)
	}
	content := managerapi.HostedZone{Serial: 1, SOA: soaOf(z.Spec.Hosted.SOA), NS: z.Spec.Hosted.Nameservers, Records: recs}
	mustNoErr(t, zone.ValidateContent(hostedApex, content), "zone manager check")

	refused := []struct{ ns, set, name, typ string }{
		{"games", "bad", "bad.example.com", "A"},
		{"games", "bad", "_minecraft._tcp.bad.example.com", "SRV"},
		{"gameplane", "mail", "example.com", "MX"},
	}
	for _, r := range refused {
		st := statusOf(statuses[keyFor(r.ns, r.set)], r.name, r.typ)
		if st == nil || st.State != crd.RecordStateNotPublished || st.Reason == "" {
			t.Errorf("%s %s status = %+v, want NotPublished with a reason", r.typ, r.name, st)
		}
	}
}
