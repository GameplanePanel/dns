package dnsname

import "testing"

func TestCanonical(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"example.com":         "example.com",
		"Play.Example.COM.":   "play.example.com",
		"  play.example.com ": "play.example.com",
		" example.com. ":      "example.com",
		"example.com..":       "example.com.",
		".":                   "",
	}
	for in, want := range cases {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}
