package oar

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
)

// validateWords rejects copy that binds a reason's words without a table to
// resolve them, a table whose words nobody binds, and one that reads a fact
// the rule does not require. The same holds for a shared passage. A scenario may give only a declared reason.
func validateWords(r *Rule) error {
	refs := copyRefs(r.Copy)
	bound := slices.Contains(refs, oarcopy.ReasonCauseFact) || slices.Contains(refs, oarcopy.ReasonFixFact)
	if bound != (r.Reasons != nil) {
		return fmt.Errorf("rule %s: copy that binds %s or %s and x-paintedwolf-reasons need each other", r.ID, oarcopy.ReasonCauseFact, oarcopy.ReasonFixFact)
	}
	read, err := wordReferences(r)
	if err != nil {
		return err
	}
	for _, name := range read {
		if !slices.Contains(r.RequiresFacts, name) {
			return fmt.Errorf("rule %s: its words read %s, which requires_facts does not list", r.ID, name)
		}
	}
	if r.Reasons == nil {
		return nil
	}
	name := strings.TrimPrefix(r.Reasons.Fact, oarcopy.HostFactNamespace+".")
	for _, scenario := range r.Scenarios {
		if value, ok := scenario.Vars[name].(string); ok && !slices.Contains(r.Reasons.Values, value) {
			return fmt.Errorf("rule %s: scenario %s gives %s = %q, which is not one of its values", r.ID, scenario.ID, r.Reasons.Fact, value)
		}
	}
	return nil
}

// wordReferences lists the facts read by the words a rule's copy binds.
func wordReferences(r *Rule) ([]string, error) {
	passages, err := oarcopy.LoadPassages()
	if err != nil {
		return nil, err
	}
	refs := r.Reasons.References()
	for _, name := range copyRefs(r.Copy) {
		refs = append(refs, passages.References(name)...)
	}
	return refs, nil
}
