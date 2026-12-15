// Package dnsname holds the one way the dns component compares DNS names.
package dnsname

import "strings"

// Canonical returns name the way DNS compares it: surrounding spaces and one
// trailing dot dropped, and lowercased. "Play.Example.com." and
// "play.example.com" have the same canonical form.
func Canonical(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}
