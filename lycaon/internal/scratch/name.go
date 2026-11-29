package scratch

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"strings"
)

// Names resolves the durable assignment in either direction.
type Names interface {
	NameFor(ctx context.Context, sessionID string) (name string, found bool, err error)
	SessionFor(ctx context.Context, name string) (sessionID string, found bool, err error)
}

const (
	NameLength   = 10
	NameAttempts = 16
)

// NewName returns a random base32 folder name. The store owns uniqueness.
func NewName() string {
	var entropy [7]byte
	rand.Read(entropy[:])
	return strings.ToLower(base32.StdEncoding.EncodeToString(entropy[:])[:NameLength])
}
