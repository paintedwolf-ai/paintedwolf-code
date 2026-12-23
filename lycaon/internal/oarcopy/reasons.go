package oarcopy

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
	"gopkg.in/yaml.v3"
)

// ReasonCauseFact and ReasonFixFact carry the words a policy gives the reason
// of this occurrence. Only copy may bind them: a rule decides on the reason.
const (
	ReasonCauseFact = HostFactNamespace + ".reason_cause"
	ReasonFixFact   = HostFactNamespace + ".reason_fix"
)

// ReasonTable is a policy's words for one closed set of reasons. The host
// raises the reason as a fact. Copy cannot compare values, so the table picks
// the words and copy binds them.
type ReasonTable struct {
	// Fact is the string fact that carries the reason.
	Fact string `yaml:"fact"`
	// Values are the reasons, generated from their vocabulary.
	Values []string `yaml:"values"`
	// Words holds one entry for each value.
	Words map[string]ReasonWords `yaml:"words"`
}

// ReasonWords are copy templates over the facts of the occurrence.
type ReasonWords struct {
	Cause string `yaml:"cause"`
	// Fix is empty when the reason has no known remedy.
	Fix string `yaml:"fix,omitempty"`
}

// UnmarshalYAML refuses a table that leaves a value without words, explains a
// value the vocabulary does not have, or cannot render.
func (t *ReasonTable) UnmarshalYAML(node *yaml.Node) error {
	type table ReasonTable
	if err := node.Decode((*table)(t)); err != nil {
		return err
	}
	if t.Fact == "" || len(t.Values) == 0 {
		return fmt.Errorf("reasons: fact and values are required")
	}
	for _, value := range t.Values {
		if strings.TrimSpace(t.Words[value].Cause) == "" {
			return fmt.Errorf("reasons: %s = %q has no words", t.Fact, value)
		}
	}
	for _, value := range slices.Sorted(maps.Keys(t.Words)) {
		if !slices.Contains(t.Values, value) {
			return fmt.Errorf("reasons: %q is not a value of %s", value, t.Fact)
		}
		for _, text := range []string{t.Words[value].Cause, t.Words[value].Fix} {
			if _, err := oarcore.ParseCopy(text); err != nil {
				return fmt.Errorf("reasons: %s: %w", value, err)
			}
		}
	}
	return nil
}

// References lists the facts the table reads: the reason and whatever its
// words bind.
func (t *ReasonTable) References() []string {
	if t == nil {
		return nil
	}
	refs := map[string]bool{t.Fact: true}
	for _, words := range t.Words {
		for _, text := range []string{words.Cause, words.Fix} {
			bindings, _ := oarcore.ParseCopy(text)
			for _, binding := range bindings {
				refs[binding.Name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(refs))
}

// BindReasonWords returns facts with the words the table gives this
// occurrence's reason. An occurrence without a reason has none.
func BindReasonWords(t *ReasonTable, facts map[string]any) map[string]any {
	if t == nil {
		return facts
	}
	reason, _ := facts[t.Fact].(string)
	words := t.Words[reason]
	out := maps.Clone(facts)
	if out == nil {
		out = map[string]any{}
	}
	out[ReasonCauseFact] = strings.TrimSpace(oarcore.RenderCopy(words.Cause, facts))
	out[ReasonFixFact] = strings.TrimSpace(oarcore.RenderCopy(words.Fix, facts))
	return out
}
