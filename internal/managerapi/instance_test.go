package managerapi

import (
	"encoding/hex"
	"testing"
)

func TestProcessInstanceIsStableAndRandom(t *testing.T) {
	id := ProcessInstance()
	if b, err := hex.DecodeString(id); err != nil || len(b) != 16 {
		t.Fatalf("ProcessInstance() = %q, want 32 hex characters", id)
	}
	if again := ProcessInstance(); again != id {
		t.Fatalf("ProcessInstance() changed within one process: %q then %q", id, again)
	}
	if other := newInstanceID(); other == id {
		t.Fatalf("a new instance id equals the process instance %q", id)
	}
}
