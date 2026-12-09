// Package codevalue holds the policy code value type. Only the policycode tree
// constructs one: from the generated catalog, or from a registry row.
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

// UnmarshalText accepts only a declared code.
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

// Resolve finds a declared code by identifier; policycode installs it.
var Resolve = func(string) (Code, bool) { return Code{}, false }
