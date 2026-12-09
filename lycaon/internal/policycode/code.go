// Package policycode names every policy code the stock catalogs declare, so
// host code raises a code only by naming a declared one. The values are
// generated from the policy registry, the approval outcome catalog and the
// retired code catalog.
package policycode

import "github.com/lycaon/lycaon/internal/policycode/internal/codevalue"

// Code is a declared policy code. Its zero value is no code.
type Code = codevalue.Code

// Resolve returns the stock catalog code id names, for a code read from data:
// a live row, an approval outcome or a retired code. A code an installed pack
// declares resolves through the registered package.
func Resolve(id string) (Code, bool) {
	return codevalue.Stock(id)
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
