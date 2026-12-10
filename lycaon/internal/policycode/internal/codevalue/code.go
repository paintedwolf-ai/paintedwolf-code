// Package codevalue holds the policy code value type. Only the policycode tree
// constructs one: from the generated stock catalog, or from a registry row.
package codevalue

import (
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

// Code is one declared policy code and the result visibility it declares.
// The zero value is no code.
type Code struct {
	id         string
	visibility api.ToolResultUiVisibility
}

// New returns the code a catalog row declares.
func New(id string, visibility api.ToolResultUiVisibility) Code {
	return Code{id: id, visibility: visibility}
}

// Stock returns the stock catalog code with identifier id: a live row, an
// approval outcome, or a retired code.
func Stock(id string) (Code, bool) {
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
	code, ok := Stock(string(text))
	if !ok {
		return fmt.Errorf("undeclared policy code %q", text)
	}
	*c = code
	return nil
}
