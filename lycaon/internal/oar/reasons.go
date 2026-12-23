package oar

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/oarcopy"
)

// validateReasons rejects copy that binds a reason's words without a table to
// resolve them, a table whose words nobody binds, and one that reads a fact
// the rule does not require.
func validateReasons(r *Rule) error {
	refs := copyRefs(r.Copy)
	bound := slices.Contains(refs, oarcopy.ReasonCauseFact) || slices.Contains(refs, oarcopy.ReasonFixFact)
	if bound != (r.Reasons != nil) {
		return fmt.Errorf("rule %s: copy that binds %s or %s and x-paintedwolf-reasons need each other", r.ID, oarcopy.ReasonCauseFact, oarcopy.ReasonFixFact)
	}
	for _, name := range r.Reasons.References() {
		if !slices.Contains(r.RequiresFacts, name) {
			return fmt.Errorf("rule %s: reasons read %s, which requires_facts does not list", r.ID, name)
		}
	}
	return nil
}
