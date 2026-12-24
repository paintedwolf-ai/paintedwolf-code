// Package policycode names every policy code the stock catalogs declare, so
// host code raises a code only by naming a declared one. The values are
// generated from the policy registry, the approval outcome catalog and the
// retired code catalog.
package policycode

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
	"github.com/lycaon/lycaon/pkg/api"
)

// Code is one declared policy code and the result visibility it declares.
// The zero value is no code.
type Code struct {
	id         string
	visibility api.ToolResultUiVisibility
}

// New returns the code a catalog row declares. Only the policycode tree can
// name a Key, so only it constructs a code: from the generated stock catalog,
// or from a registry row.
func New(id string, visibility api.ToolResultUiVisibility, _ codevalue.Key) Code {
	return Code{id: id, visibility: visibility}
}

// Resolve returns the stock catalog code id names, for a code read from data:
// a live row, an approval outcome or a retired code. A code an installed pack
// declares resolves through the registered package.
func Resolve(id string) (Code, bool) {
	code, ok := stock[id]
	return code, ok
}

// String returns the code's identifier.
func (c Code) String() string { return c.id }

// IsZero reports no code.
func (c Code) IsZero() bool { return c.id == "" }

// UIVisibility returns the visibility the code declares; a result with no
// code is an ordinary result.
func (c Code) UIVisibility() api.ToolResultUiVisibility {
	if c.IsZero() {
		return api.ToolResultUiVisibilityNormal
	}
	return c.visibility
}

// MarshalText encodes the identifier.
func (c Code) MarshalText() ([]byte, error) { return []byte(c.id), nil }

// UnmarshalText accepts only a stock catalog code. A record that may carry an
// installed pack's code stores the identifier and resolves it against the
// effective registry.
func (c *Code) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*c = Code{}
		return nil
	}
	code, ok := Resolve(string(text))
	if !ok {
		return fmt.Errorf("undeclared policy code %q", text)
	}
	*c = code
	return nil
}

// Strings returns the identifiers of codes, for wire fields.
func Strings(codes []Code) []string {
	if codes == nil {
		return nil
	}
	out := make([]string, len(codes))
	for i, code := range codes {
		out[i] = code.String()
	}
	return out
}
