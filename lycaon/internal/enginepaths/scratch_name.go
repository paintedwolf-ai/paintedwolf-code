package enginepaths

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

const (
	ScratchNameLength   = 10
	ScratchNameAttempts = 16
)

// NewScratchName returns a random base32 folder name. The store owns uniqueness.
func NewScratchName() string {
	var entropy [7]byte
	rand.Read(entropy[:])
	return strings.ToLower(base32.StdEncoding.EncodeToString(entropy[:])[:ScratchNameLength])
}
