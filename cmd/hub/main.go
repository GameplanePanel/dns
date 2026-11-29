// Command hub is the cluster-side DNS hub. It is a scaffold until spec 046
// lands the hub implementation.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

var errNotImplemented = errors.New("dns hub: not implemented yet")

func run(args []string) error {
	fs := flag.NewFlagSet("dns-hub", flag.ContinueOnError)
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
