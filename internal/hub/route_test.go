package hub

import (
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	"github.com/GameplanePanel/gameplane/dns/internal/managerapi"
)

func TestRouteLongestSuffixOnLabelBoundary(t *testing.T) {
	zones := []crd.DNSZone{
		{Spec: crd.DNSZoneSpec{Zone: "example.com"}},
		{Spec: crd.DNSZoneSpec{Zone: "ample.com"}},
		{Spec: crd.DNSZoneSpec{Zone: "play.example.com"}},
		{Spec: crd.DNSZoneSpec{Zone: "paused.example.org", Paused: true}},
	}
	cases := []struct {
		name string
		want string
	}{
		{"play.example.com", "play.example.com"},
		{"mc.play.example.com", "play.example.com"},
		{"www.example.com", "example.com"},
		{"example.com", "example.com"},
		{"notample.com", ""},
		{"xample.com", ""},
		{"Play.Example.COM.", "play.example.com"},
		{"ample.com", "ample.com"},
		{"host.paused.example.org", "paused.example.org"},
		{"example.net", ""},
	}
	for _, tc := range cases {
		got := Route(tc.name, zones)
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("Route(%q) = %q, want no zone", tc.name, got.Spec.Zone)
		case tc.want != "" && (got == nil || got.Spec.Zone != tc.want):
			t.Errorf("Route(%q) = %v, want %q", tc.name, got, tc.want)
		}
	}
}

func TestBackoffDoublesAndCaps(t *testing.T) {
	if backoff(1) != 5*time.Second || backoff(2) != 10*time.Second || backoff(4) != 40*time.Second {
		t.Fatalf("backoff does not double: %v %v %v", backoff(1), backoff(2), backoff(4))
	}
	if backoff(10) != 5*time.Minute || backoff(100) != 5*time.Minute {
		t.Fatalf("backoff does not cap at 5 minutes: %v %v", backoff(10), backoff(100))
	}
}

func TestRetryAfterIsHonouredAndBlocksZone(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	h, _ := newTestHub(t, clock, nil)
	h.noteFailure("example.com", &managerapi.Error{Code: managerapi.CodeRateLimited, RetryAfterSeconds: 90})
	left, blocked := h.blocked("example.com")
	if !blocked || left != 90*time.Second {
		t.Fatalf("blocked = %v, %v; want true, 90s", blocked, left)
	}
	clock.t = clock.t.Add(91 * time.Second)
	if _, blocked := h.blocked("example.com"); blocked {
		t.Fatal("zone still blocked after RetryAfter elapsed")
	}
	h.noteFailure("example.com", errTransport)
	h.noteSuccess("example.com")
	if _, blocked := h.blocked("example.com"); blocked {
		t.Fatal("success did not close the backoff window")
	}
}
