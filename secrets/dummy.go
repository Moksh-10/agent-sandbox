// Package secrets implements the "secret the machine never has" pattern:
// the sandbox only ever sees a dummy token; the real value is substituted on
// the way out (see egress/). Shape and scan semantics follow
// https://boxd.sh/blog/a-secret-the-machine-never-has/
package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

// DummyPrefix marks a placeholder the guest may treat as a real key.
// Fixed length + unguessable hex so a literal byte scan cannot collide with
// ordinary traffic (boxd uses "bxds_"; we use "sbds_" for this learning repo).
const DummyPrefix = "sbds_"

// DummyLen is len(DummyPrefix) + 32 hex chars.
const DummyLen = 5 + 32

// NewDummy returns a fresh dummy of the canonical shape.
func NewDummy() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return DummyPrefix + hex.EncodeToString(b[:]), nil
}

// IsDummy reports whether s has the exact dummy shape.
func IsDummy(s string) bool {
	if len(s) != DummyLen || !strings.HasPrefix(s, DummyPrefix) {
		return false
	}
	for _, c := range s[len(DummyPrefix):] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// MustDummy is NewDummy or panics (tests / startup).
func MustDummy() string {
	d, err := NewDummy()
	if err != nil {
		panic(fmt.Sprintf("secrets: %v", err))
	}
	return d
}
