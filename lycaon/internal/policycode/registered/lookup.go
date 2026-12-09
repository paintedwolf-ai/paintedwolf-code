// Package registered resolves a code read from data against every policy row
// the effective catalog holds, including installed packs' rules.
package registered

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
)

// Lookup returns the code id names: a stock catalog code, or a row of the
// effective policy registry.
func Lookup(id string) (policycode.Code, bool) {
	id = strings.TrimSpace(id)
	if code, ok := policycode.Lookup(id); ok {
		return code, true
	}
	all, err := hintregistry.EffectiveProperties()
	if err != nil {
		return policycode.Code{}, false
	}
	props, ok := all[id]
	if !ok {
		return policycode.Code{}, false
	}
	return codevalue.New(id, props.UIVisibility), true
}
