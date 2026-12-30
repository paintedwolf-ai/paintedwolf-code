package oar

import "slices"

// selectorMatches applies the tools clause: the occurrence's tool is one of
// the listed names, and no tool never matches ([OAR-SEL-6]).
func selectorMatches(sel Selector, values map[string]any) bool {
	want, ok := sel["tools"]
	if !ok {
		return true
	}
	tool, _ := values["tool"].(string)
	return tool != "" && slices.Contains(want, tool)
}

// matchesSelector assembles the facts a rule selects on and applies its selector.
func (h *evalHolder) matchesSelector(r *Rule, gc *GuardContext) (bool, error) {
	if err := AssembleFacts(gc, r.Selector.Clauses()); err != nil {
		return false, err
	}
	if len(r.Selector) == 0 {
		return true, nil
	}
	facts, err := h.activationFor(gc)
	if err != nil {
		return false, err
	}
	if r.document != nil {
		return r.document.MatchSelector(facts)
	}
	return selectorMatches(r.Selector, facts), nil
}
