// Command manager is a per-provider DNS record manager. It is a scaffold until
// spec 046 lands the manager implementation.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

var errNotImplemented = errors.New("dns manager: not implemented yet")

func run(args []string) error {
	fs := flag.NewFlagSet("dns-manager", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	return errNotImplemented
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
