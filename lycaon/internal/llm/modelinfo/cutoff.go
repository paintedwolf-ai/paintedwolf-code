package modelinfo

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// CutoffRule maps exact model IDs or declared prefixes to a knowledge-cutoff month.
type CutoffRule struct {
	// Models is a list of case-insensitive exact model IDs.
	Models []string `yaml:"models,omitempty"`
	// Prefixes is a list of case-insensitive model ID prefixes.
	Prefixes []string `yaml:"prefixes,omitempty"`
	// LegacyMatch identifies unsupported substring rules in device settings.
	LegacyMatch DeviceSubstring `yaml:"match,omitempty"`
	// Cutoff is the approximate end of the family's training data, "YYYY-MM".
	Cutoff string `yaml:"cutoff"`
}

const cutoffMonthLayout = "2006-01"

func cloneCutoffRules(rules []CutoffRule) []CutoffRule {
	if len(rules) == 0 {
		return nil
	}
	own := make([]CutoffRule, len(rules))
	for i, r := range rules {
		r.Models = slices.Clone(r.Models)
		r.Prefixes = slices.Clone(r.Prefixes)
		r.LegacyMatch = slices.Clone(r.LegacyMatch)
		own[i] = r
	}
	return own
}

// ValidateCutoffRules rejects rules with retired match: keys, empty or
// duplicate IDs/prefixes, or a cutoff that is not a YYYY-MM month.
func ValidateCutoffRules(rules []CutoffRule) error {
	specs := make([]ModelIDRuleSpec, len(rules))
	for i, rule := range rules {
		specs[i] = rule.ModelIDs()
	}
	if err := ValidateModelRuleSet("model_cutoff", specs); err != nil {
		return err
	}
	for i, rule := range rules {
		if _, err := time.Parse(cutoffMonthLayout, strings.TrimSpace(rule.Cutoff)); err != nil {
			return fmt.Errorf("model_cutoff[%d]: cutoff %q is not YYYY-MM", i, rule.Cutoff)
		}
	}
	return nil
}

// ResolveModelCutoffFor resolves the knowledge-cutoff month against this pinned snapshot.
func (s *CatalogSnapshot) ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	if s == nil {
		return ""
	}
	rule, ok := MatchModelRuleFor(ns, model, s.cutoffs, func(r CutoffRule) (ModelIDRuleSpec, bool) {
		return r.ModelIDs(), true
	})
	if !ok {
		return ""
	}
	return strings.TrimSpace(rule.Cutoff)
}

func (r CutoffRule) ModelIDs() ModelIDRuleSpec {
	return ModelIDRuleSpec{
		Models:      r.Models,
		Prefixes:    r.Prefixes,
		LegacyMatch: r.LegacyMatch,
	}
}
