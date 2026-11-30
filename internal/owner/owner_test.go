package owner

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestMarkerNameAndString(t *testing.T) {
	if got := MarkerName("play.example.com"); got != "_gameplane-owner.play.example.com" {
		t.Fatalf("MarkerName = %q", got)
	}
	m := Marker{Cluster: "prod-eu.1", Namespace: "games", Name: "mc-survival", Type: "SRV"}
	want := "v=1;cluster=prod-eu.1;ref=games/mc-survival;type=SRV"
	if got := m.String(); got != want {
		t.Fatalf("String = %q, want %q", got, want)
	}
}

func TestParseRoundTrip(t *testing.T) {
	for _, m := range []Marker{
		{Cluster: "c1", Namespace: "games", Name: "mc", Type: "A"},
		{Cluster: "prod-eu.1", Namespace: "ns_1", Name: "a.b-c", Type: "AAAA"},
		{Cluster: "x", Namespace: "y", Name: "z", Type: "SRV"},
	} {
		got, err := Parse(m.String())
		if err != nil {
			t.Fatalf("Parse(%q): %v", m.String(), err)
		}
		if got != m {
			t.Fatalf("Parse(%q) = %+v, want %+v", m.String(), got, m)
		}
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	long := strings.Repeat("a", 254)
	cases := map[string]string{
		"empty":                 "",
		"only version":          "v=1",
		"three fields":          "v=1;cluster=c;ref=ns/n",
		"five fields":           "v=1;cluster=c;ref=ns/n;type=A;extra=1",
		"trailing semicolon":    "v=1;cluster=c;ref=ns/n;type=A;",
		"unknown version 2":     "v=2;cluster=c;ref=ns/n;type=A",
		"empty version":         "v=;cluster=c;ref=ns/n;type=A",
		"uppercase version key": "V=1;cluster=c;ref=ns/n;type=A",
		"wrong order":           "cluster=c;v=1;ref=ns/n;type=A",
		"missing cluster value": "v=1;cluster=;ref=ns/n;type=A",
		"cluster with equals":   "v=1;cluster=c=d;ref=ns/n;type=A",
		"cluster with space":    "v=1;cluster=c d;ref=ns/n;type=A",
		"cluster too long":      "v=1;cluster=" + long + ";ref=ns/n;type=A",
		"ref without slash":     "v=1;cluster=c;ref=nsn;type=A",
		"ref empty namespace":   "v=1;cluster=c;ref=/n;type=A",
		"ref empty name":        "v=1;cluster=c;ref=ns/;type=A",
		"ref two slashes":       "v=1;cluster=c;ref=ns/a/b;type=A",
		"ref with semicolon":    "v=1;cluster=c;ref=ns;x/n;type=A",
		"type CNAME":            "v=1;cluster=c;ref=ns/n;type=CNAME",
		"type lowercase":        "v=1;cluster=c;ref=ns/n;type=a",
		"type trailing space":   "v=1;cluster=c;ref=ns/n;type=A ",
		"type empty":            "v=1;cluster=c;ref=ns/n;type=",
		"missing type key":      "v=1;cluster=c;ref=ns/n;A",
		"newline in cluster":    "v=1;cluster=c\n;ref=ns/n;type=A",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(in)
			if err == nil {
				t.Fatalf("Parse(%q) accepted malformed input", in)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Parse(%q) error %v does not wrap ErrInvalid", in, err)
			}
		})
	}
}

func TestParseValuesMultipleTypes(t *testing.T) {
	values := []string{
		"v=1;cluster=c1;ref=games/mc;type=A",
		"v=1;cluster=c1;ref=games/mc;type=AAAA",
	}
	got, err := ParseValues(values)
	if err != nil {
		t.Fatalf("ParseValues: %v", err)
	}
	want := []Marker{
		{Cluster: "c1", Namespace: "games", Name: "mc", Type: "A"},
		{Cluster: "c1", Namespace: "games", Name: "mc", Type: "AAAA"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseValues = %+v, want %+v", got, want)
	}
}

func TestParseValuesRejects(t *testing.T) {
	cases := map[string][]string{
		"no values":           {},
		"duplicate type":      {"v=1;cluster=c1;ref=games/mc;type=A", "v=1;cluster=c1;ref=games/mc;type=A"},
		"different cluster":   {"v=1;cluster=c1;ref=games/mc;type=A", "v=1;cluster=c2;ref=games/mc;type=AAAA"},
		"different server":    {"v=1;cluster=c1;ref=games/mc;type=A", "v=1;cluster=c1;ref=games/other;type=AAAA"},
		"one malformed value": {"v=1;cluster=c1;ref=games/mc;type=A", "garbage"},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseValues(values); err == nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("ParseValues(%q) = %v, want ErrInvalid", values, err)
			}
		})
	}
}

// FuzzParse checks that anything Parse accepts is exactly what String produces,
// so the strict parser cannot accept a second spelling of the same marker.
func FuzzParse(f *testing.F) {
	f.Add("v=1;cluster=c1;ref=games/mc;type=A")
	f.Add("v=1;cluster=prod-eu.1;ref=ns_1/a.b-c;type=SRV")
	f.Add("v=2;cluster=c1;ref=games/mc;type=A")
	f.Add("v=1;cluster=;ref=/;type=")
	f.Add(";;;")
	f.Fuzz(func(t *testing.T, s string) {
		m, err := Parse(s)
		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Parse(%q) error %v does not wrap ErrInvalid", s, err)
			}
			return
		}
		if m.String() != s {
			t.Fatalf("Parse(%q) accepted a non-canonical form; String() = %q", s, m.String())
		}
	})
}
