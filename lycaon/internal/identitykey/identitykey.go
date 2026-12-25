// Package identitykey defines the key that grant, approval, coalescing and
// ledger state is held under. A key is built only by Of, which refuses an
// empty principal part, so principals without an identity can never share one
// bucket. The zero Key is unusable: it is what a refused construction leaves.
package identitykey

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Key identifies one principal's state. Only this package converts to it.
type Key string

const sep = "\x00"

// ErrEmptyPart is the class of every refused construction.
var ErrEmptyPart = errors.New("identity key part is empty")

// PartError names the refused part by position.
type PartError struct {
	Index int
	// Separator is true when the part contains the separator, which would let
	// two different part lists produce one key.
	Separator bool
}

func (e *PartError) Error() string {
	if e.Separator {
		return fmt.Sprintf("identity key part %d contains the separator", e.Index)
	}
	return fmt.Sprintf("identity key part %d is empty", e.Index)
}

func (e *PartError) Unwrap() error { return ErrEmptyPart }

// Of joins the principal parts of a key. Each part is trimmed; a blank part or
// one holding the separator is refused, and so is a call with no parts.
func Of(parts ...string) (Key, error) {
	if len(parts) == 0 {
		return "", &PartError{Index: 0}
	}
	trimmed := make([]string, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return "", &PartError{Index: i}
		}
		if strings.Contains(part, sep) {
			return "", &PartError{Index: i, Separator: true}
		}
		trimmed[i] = part
	}
	return Key(strings.Join(trimmed, sep)), nil
}

// With appends qualifiers that distinguish states of one principal and may be
// empty, such as canonical arguments. The zero key stays zero.
func (k Key) With(qualifiers ...string) Key {
	if k == "" {
		return ""
	}
	out := string(k)
	for _, q := range qualifiers {
		out += sep + q
	}
	return Key(out)
}

// Valid reports whether the key was built by a successful Of.
func (k Key) Valid() bool { return k != "" }

// String returns the key's bytes for ledgers and maps keyed by string.
func (k Key) String() string { return string(k) }

// Digest returns prefix followed by the key's SHA-256 digest, for keys that are
// stored or compared without their parts. The zero key stays zero.
func (k Key) Digest(prefix string) Key {
	if k == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(k))
	return Key(prefix + base64.RawURLEncoding.EncodeToString(sum[:]))
}
