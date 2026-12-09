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
			return codevalue.New(id, props.UIVisibility), true
		}
	}
	return policycode.Resolve(id)
}
