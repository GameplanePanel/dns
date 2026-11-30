package hub

import (
	"testing"
	"time"

	"github.com/GameplanePanel/gameplane/dns/internal/crd"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestTouchesZone(t *testing.T) {
	cases := []struct {
		name string
		rs   crd.DNSRecordSet
		want bool
	}{
		{
			name: "spec zone matches the apex",
			rs:   crd.DNSRecordSet{Spec: crd.DNSRecordSetSpec{Zone: "Example.com."}},
			want: true,
		},
		{
			name: "record at the apex",
			rs: crd.DNSRecordSet{Spec: crd.DNSRecordSetSpec{
				Zone:    "other.net",
				Records: []crd.RecordSpec{{Name: "example.com."}},
			}},
			want: true,
		},
		{
			name: "record below the apex",
			rs: crd.DNSRecordSet{Spec: crd.DNSRecordSetSpec{
				Records: []crd.RecordSpec{{Name: "play.Example.com"}},
			}},
			want: true,
		},
		{
			name: "record in a different domain that ends with the apex text",
			rs: crd.DNSRecordSet{Spec: crd.DNSRecordSetSpec{
				Records: []crd.RecordSpec{{Name: "notexample.com"}},
			}},
			want: false,
		},
		{
			name: "status zone matches the apex",
			rs: crd.DNSRecordSet{Status: crd.DNSRecordSetStatus{
				Records: []crd.RecordStatus{{Name: "x", Zone: "EXAMPLE.com"}},
			}},
			want: true,
		},
		{
			name: "no reference to the zone",
			rs: crd.DNSRecordSet{
				Spec: crd.DNSRecordSetSpec{
					Zone:    "other.net",
					Records: []crd.RecordSpec{{Name: "x.other.net"}},
				},
				Status: crd.DNSRecordSetStatus{
					Records: []crd.RecordStatus{{Name: "x.other.net", Zone: ""}},
				},
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := touchesZone(&tc.rs, "example.com"); got != tc.want {
				t.Fatalf("touchesZone = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMapZoneToSetsRequeuesOnlyTouchingSets(t *testing.T) {
	touching := &crd.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Name: "mc-set", Namespace: "gameplane"},
		Spec: crd.DNSRecordSetSpec{
			Zone:    "example.com",
			Records: []crd.RecordSpec{{Name: "play.example.com", Type: "A"}},
		},
	}
	unrelated := &crd.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Name: "other-set", Namespace: "gameplane"},
		Spec: crd.DNSRecordSetSpec{
			Zone:    "other.net",
			Records: []crd.RecordSpec{{Name: "x.other.net", Type: "A"}},
		},
	}
	zone := &crd.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "example"},
		Spec:       crd.DNSZoneSpec{Zone: "Example.com.", Kind: crd.ZoneKindProvider},
	}

	h, _ := newTestHub(t, &testClock{t: time.Unix(1_700_000_000, 0)}, nil, touching, unrelated)

	reqs := h.mapZoneToSets(t.Context(), zone)
	if len(reqs) != 1 {
		t.Fatalf("mapZoneToSets returned %d requests, want 1: %+v", len(reqs), reqs)
	}
	if reqs[0].Namespace != "gameplane" || reqs[0].Name != "mc-set" {
		t.Fatalf("request = %+v, want gameplane/mc-set", reqs[0].NamespacedName)
	}
}

func TestMapZoneToSetsIgnoresOtherObjects(t *testing.T) {
	h := &Hub{}
	var obj client.Object = &crd.DNSRecordSet{}
	if reqs := h.mapZoneToSets(t.Context(), obj); reqs != nil {
		t.Fatalf("mapZoneToSets for a non-zone object = %+v, want nil", reqs)
	}
}
