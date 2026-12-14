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
	// LegacyMatch captures the retired `match:` key when decoding local config
	// so local rules can be skipped with a settings diagnostic while shipped
	// catalogs refuse it at load.
	LegacyMatch []string `yaml:"match,omitempty"`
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
		specs[i] = ModelIDRuleSpec{
			Models:      rule.Models,
			Prefixes:    rule.Prefixes,
			LegacyMatch: rule.LegacyMatch,
		}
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

// SetCutoffRules updates only the cutoff rules on the active catalog snapshot.
func SetCutoffRules(rules []CutoffRule) {
	own := cloneCutoffRules(rules)
	catalogWriteMu.Lock()
	next := copyCatalogSnapshot(activeCatalog.Load())
	next.cutoffs = own
	storeActiveCatalogLocked(next)
	catalogWriteMu.Unlock()
}

// ActiveCutoffRules returns a copy of the active cutoff rules from the pinned snapshot.
func ActiveCutoffRules() []CutoffRule {
	if snap := activeCatalog.Load(); snap != nil {
		return cloneCutoffRules(snap.cutoffs)
	}
	return nil
}

// ResolveModelCutoffFor returns the knowledge-cutoff month ("YYYY-MM") for a
// model id under a known provider namespace (exact ID, else longest declared
// prefix), or "" when no rule matches.
func ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	return activeCatalog.Load().ResolveModelCutoffFor(ns, model)
}

// ResolveModelCutoffFor resolves the knowledge-cutoff month against this pinned snapshot.
func (s *CatalogSnapshot) ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	if s == nil {
		return ""
	}
	rule, ok := MatchModelRuleFor(ns, model, s.cutoffs, func(r CutoffRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	})
	if !ok {
		return ""
	}
	return strings.TrimSpace(rule.Cutoff)
}
