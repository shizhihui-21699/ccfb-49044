// Package id generates opaque identifiers without external dependencies.
package id

import (
	"crypto/rand"
	"encoding/hex"
)

// New returns a 128-bit random hex identifier (32 chars).
func New() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is not recoverable in a service context.
		panic("id: cannot read cryptographic random source: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
