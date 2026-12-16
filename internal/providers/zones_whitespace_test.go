package providers

import (
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
)

// Zone names are compared in canonical form: surrounding space, a trailing
// dot and case do not matter, on either the request or the DNSZone side.
func TestZonesOpenToleratesSpaceAroundZoneNames(t *testing.T) {
	c := zonesFixture(t, nil,
		providerZone("test-lan", " Test.LAN. ", crd.ZoneKindProvider, "rfc2136", "creds"),
		credentialsSecret("creds", map[string]string{ProviderLabel: "rfc2136"}))
	for _, zone := range []string{"test.lan", " test.lan ", "\ttest.lan.\n"} {
		built := false
		build := func(string, map[string][]byte) (Provider, error) {
			built = true
			return nil, nil
		}
		if _, err := zonesFor(c, build).Open(t.Context(), zone); err != nil {
			t.Fatalf("Open(%q): %v", zone, err)
		}
		if !built {
			t.Fatalf("Open(%q) did not find the zone", zone)
		}
	}
}
