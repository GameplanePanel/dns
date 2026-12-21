package providers

import (
	"testing"

	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

// Credentials that may write but not read the zone fail the zone check: no
// record could be published with them. The probe record is still removed.
func TestCheckZoneFailsWhenZoneCannotBeRead(t *testing.T) {
	p := newFault()
	p.getErr = &managerapi.Error{Code: managerapi.CodeNoWritePermission, Message: "the server refused the zone transfer"}
	resp, err := testManager(p, nil).CheckZone(t.Context(), "example.com")
	if err == nil || resp.OK {
		t.Fatalf("CheckZone = %+v, %v; want an error", resp, err)
	}
	if got := codeOf(t, err); got != managerapi.CodeNoWritePermission {
		t.Fatalf("code = %q, want no_write_permission", got)
	}
	if len(p.sets) != 0 {
		t.Fatalf("probe record left behind: %+v", p.sets)
	}

	p.getErr = errCoverageBackend
	_, err = testManager(p, nil).CheckZone(t.Context(), "example.com")
	assertProviderError(t, err)
}
