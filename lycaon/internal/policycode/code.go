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

// Resolve returns the declared code id names, for a code read from data:
// every row of the effective policy catalog once the registered package is
// linked, the stock catalog before that.
func Resolve(id string) (Code, bool) {
	return codevalue.Resolve(id)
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

func init() { codevalue.Resolve = Lookup }
