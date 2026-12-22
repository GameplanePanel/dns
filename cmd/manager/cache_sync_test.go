package main

import (
	"context"
	"testing"
)

// syncFake is a cacheSyncer that records the wait and answers with ok.
type syncFake struct {
	ok    bool
	calls *[]string
}

func (f syncFake) WaitForCacheSync(context.Context) bool {
	*f.calls = append(*f.calls, "sync")
	return f.ok
}

func TestAfterCacheSync(t *testing.T) {
	cases := []struct {
		name   string
		synced bool
		want   int // calls made: the wait, then the service
	}{
		{"cache started", true, 2},
		{"context ended first", false, 1},
	}
	for _, tc := range cases {
		var calls []string
		run := afterCacheSync(syncFake{ok: tc.synced, calls: &calls}, func(context.Context) error {
			calls = append(calls, "run")
			return nil
		})
		if err := run(t.Context()); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(calls) != tc.want || calls[0] != "sync" {
			t.Errorf("%s: calls = %q, want %d starting with sync", tc.name, calls, tc.want)
		}
	}
}
