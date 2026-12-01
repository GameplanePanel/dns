package managerapi

import (
	"crypto/rand"
	"encoding/hex"
)

// processInstance identifies this manager process. It is drawn once at start,
// so a restarted manager reports a different value in HealthResponse.Instance.
var processInstance = newInstanceID()

func newInstanceID() string {
	var b [16]byte
	// crypto/rand.Read never returns an error on supported platforms.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ProcessInstance returns the identifier of this manager process.
func ProcessInstance() string { return processInstance }
