package llm

import (
	"slices"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// CatalogRevision is one validated, immutable provider-catalog generation that
// pins namespaces, thinking rules, cutoff rules, prompt-cache rules, and
// capacity together so correlated lookups observe one consistent revision.
type CatalogRevision struct {
	Namespaces       []providerkind.ModelIDNamespace
	ThinkingRules    []modelinfo.ThinkingRule
	CutoffRules      []CutoffRule
	PromptCacheRules []providerprofile.PromptCacheRule
	Capacity         CapacityPolicy
}

var activeCatalogRevision atomic.Pointer[CatalogRevision]

func newCatalogRevision(
	namespaces []providerkind.ModelIDNamespace,
	thinking []modelinfo.ThinkingRule,
	cutoffs []CutoffRule,
	promptCache []providerprofile.PromptCacheRule,
	capacity CapacityPolicy,
) *CatalogRevision {
	ns := make([]providerkind.ModelIDNamespace, len(namespaces))
	copy(ns, namespaces)

	think := make([]modelinfo.ThinkingRule, len(thinking))
	for i, r := range thinking {
		r.Models = slices.Clone(r.Models)
		r.Prefixes = slices.Clone(r.Prefixes)
		r.LegacyMatch = slices.Clone(r.LegacyMatch)
		r.Controls = r.Controls.Clone()
		think[i] = r
	}

	cuts := make([]CutoffRule, len(cutoffs))
	for i, r := range cutoffs {
		r.Models = slices.Clone(r.Models)
		r.Prefixes = slices.Clone(r.Prefixes)
		r.LegacyMatch = slices.Clone(r.LegacyMatch)
		cuts[i] = r
	}

	cache := make([]providerprofile.PromptCacheRule, len(promptCache))
	for i, r := range promptCache {
		r.Profiles = slices.Clone(r.Profiles)
		r.Models = slices.Clone(r.Models)
		r.Prefixes = slices.Clone(r.Prefixes)
		r.LegacyMatch = slices.Clone(r.LegacyMatch)
		cache[i] = r
	}

	capacity.HoldWaitMs = slices.Clone(capacity.HoldWaitMs)
	return &CatalogRevision{
		Namespaces:       ns,
		ThinkingRules:    think,
		CutoffRules:      cuts,
		PromptCacheRules: cache,
		Capacity:         capacity,
	}
}

// ActiveCatalogRevision returns the last validated catalog revision published
// by ProviderCatalog.Reload, or nil before any catalog has loaded.
func ActiveCatalogRevision() *CatalogRevision {
	return activeCatalogRevision.Load()
}

// Revision returns this catalog's last validated immutable revision so callers
// can evaluate correlated namespace, thinking, cutoff, prompt-cache, and
// capacity lookups against one pinned generation.
func (c *ProviderCatalog) Revision() *CatalogRevision {
	if c == nil {
		return nil
	}
	return c.revision.Load()
}

// MatchThinkingRule resolves model against this revision's thinking rules using
// this revision's namespace set.
func (r *CatalogRevision) MatchThinkingRule(model string) (modelinfo.ThinkingRule, bool) {
	if r == nil {
		return modelinfo.ThinkingRule{}, false
	}
	return modelinfo.MatchThinkingRuleInWithNamespaces(r.Namespaces, model, r.ThinkingRules)
}

// MatchThinkingRuleFor resolves model against this revision's thinking rules
// under a known provider namespace.
func (r *CatalogRevision) MatchThinkingRuleFor(ns providerkind.ModelIDNamespace, model string) (modelinfo.ThinkingRule, bool) {
	if r == nil {
		return modelinfo.ThinkingRule{}, false
	}
	return modelinfo.MatchThinkingRuleInFor(ns, model, r.ThinkingRules)
}

// ResolveModelCutoffFor resolves the knowledge cutoff month for model against
// this revision's cutoff rules under a known provider namespace.
func (r *CatalogRevision) ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	if r == nil {
		return ""
	}
	rule, ok := modelinfo.MatchModelRuleFor(ns, model, r.CutoffRules, func(c CutoffRule) ([]string, []string, bool) {
		return c.Models, c.Prefixes, true
	})
	if !ok {
		return ""
	}
	return rule.Cutoff
}

// PromptCacheForModel resolves the prompt-cache policy for model against this
// revision's prompt-cache rules.
func (r *CatalogRevision) PromptCacheForModel(base providerprofile.PromptCachePolicy, model string) providerprofile.PromptCachePolicy {
	if r == nil {
		return base
	}
	return base.ForModelIn(model, r.PromptCacheRules)
}
