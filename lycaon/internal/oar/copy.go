package oar

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

func DeclaresCopyFact(name string) bool {
	_, ok := publishedFacts[name]
	return ok
}

func copyFields(c Copy) []struct{ name, text string } {
	return []struct{ name, text string }{
		{"title", c.Title},
		{"what", c.What},
		{"cause", c.Cause},
		{"why", c.Why},
		{"fix", c.Fix},
		{"instead", c.Instead},
		{"message", c.Message},
	}
}

// RenderRuleCopy renders every authored copy member against occurrence facts.
func RenderRuleCopy(r *Rule, facts map[string]any) map[string]string {
	out, _ := renderRuleCopy(r, facts, false)
	return out
}

func renderRuleCopy(r *Rule, facts map[string]any, trackBindings bool) (map[string]string, map[string][]oarcore.EmittedBinding) {
	if r == nil {
		return map[string]string{}, nil
	}
	if r.document != nil {
		if trackBindings {
			out, emitted, err := r.document.RenderCopyWithBindings(facts)
			if err != nil {
				return map[string]string{}, nil
			}
			return out, emitted
		}
		out, err := r.document.RenderCopy(facts)
		if err != nil {
			return map[string]string{}, nil
		} // Error blocks retain identity without invalid copy.
		return out, nil
	}
	out := map[string]string{}
	var emitted map[string][]oarcore.EmittedBinding
	if trackBindings {
		emitted = map[string][]oarcore.EmittedBinding{}
	}
	for _, field := range copyFields(r.Copy) {
		if strings.TrimSpace(field.text) == "" {
			continue
		}
		if trackBindings {
			text, bindings := oarcore.RenderCopyWithBindings(field.text, facts)
			out[field.name] = text
			if len(bindings) > 0 {
				emitted[field.name] = bindings
			}
			continue
		}
		out[field.name] = oarcore.RenderCopy(field.text, facts)
	}
	return out, emitted
}

func copyRefs(c Copy) []string {
	var names []string
	seen := map[string]bool{}
	for _, field := range copyFields(c) {
		if strings.TrimSpace(field.text) == "" {
			continue
		}
		bindings, err := oarcore.ParseCopy(field.text)
		if err != nil {
			continue
		}
		for _, b := range bindings {
			if seen[b.Name] {
				continue
			}
			seen[b.Name] = true
			names = append(names, b.Name)
		}
	}
	return names
}
