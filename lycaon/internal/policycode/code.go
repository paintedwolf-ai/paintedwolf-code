// Package policycode names every policy code the stock catalogs declare, so
// host code raises a code only by naming a declared one. The values are
// generated from the policy registry and the approval outcome catalog.
package policycode

import "github.com/lycaon/lycaon/internal/policycode/internal/codevalue"

// Code is a declared policy code. Its zero value is no code.
type Code = codevalue.Code

// Lookup returns the stock catalog code with identifier id, for a code read
// from data.
func Lookup(id string) (Code, bool) {
	code, ok := generated[id]
	return code, ok
}

func init() { codevalue.Resolve = Lookup }
