// Package registered resolves a code read from data against every policy row
// the effective catalog holds, including installed packs' rules.
package registered

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
)

// Lookup returns the code id names: a row of the effective policy registry,
// or a stock catalog code such as an approval outcome or a retired code.
func Lookup(id string) (policycode.Code, bool) {
	id = strings.TrimSpace(id)
	if all, err := hintregistry.EffectiveProperties(); err == nil {
		if props, ok := all[id]; ok {
			return Row(hintregistry.Entry{Code: id, Properties: props}), true
		}
	}
	return policycode.Resolve(id)
}

// Row returns the code a policy registry row declares, for a consumer that
// compiles the row itself, such as a policy rule.
func Row(entry hintregistry.Entry) policycode.Code {
	return codevalue.New(entry.Code, entry.Properties.UIVisibility)
}
