// Package policycode names every policy code the stock catalogs declare, so
// host code raises a code only by naming a declared one. The values are
// generated from the policy registry, the approval outcome catalog and the
// retired code catalog.
package policycode

import "github.com/lycaon/lycaon/pkg/api"

// Code is one declared policy code and the result visibility it declares.
// The zero value is no code.
type Code struct {
	id         string
	visibility api.ToolResultUiVisibility
}

// String returns the code's identifier.
func (c Code) String() string { return c.id }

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
