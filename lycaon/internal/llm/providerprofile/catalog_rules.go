package providerprofile

import (
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// CatalogRules is one validated, immutable generation of catalog-derived
// lookup tables: provider namespaces, thinking rules, knowledge cutoffs, and
// prompt-cache rules. Production request builders pin one CatalogRules per
// request so correlated lookups never observe mixed generations.
type CatalogRules struct {
	model       *modelinfo.CatalogSnapshot
	promptCache []PromptCacheRule
}

var (
	catalogRulesWriteMu sync.Mutex
	activeCatalogRules  atomic.Pointer[CatalogRules]
)

// NewCatalogRules constructs one immutable generation of namespaces, thinking
// rules, cutoff rules, and prompt-cache rules without publishing it globally.
func NewCatalogRules(
	namespaces []providerkind.ModelIDNamespace,
	thinking []modelinfo.ThinkingRule,
	cutoffs []modelinfo.CutoffRule,
	promptCache []PromptCacheRule,
) *CatalogRules {
	return &CatalogRules{
		model:       modelinfo.NewCatalogSnapshot(namespaces, thinking, cutoffs),
		promptCache: ClonePromptCacheRules(promptCache),
	}
}

// PublishCatalogRules atomically publishes one validated generation of
// namespaces, thinking rules, cutoff rules, and prompt-cache rules and returns
// the immutable snapshot.
func PublishCatalogRules(
	namespaces []providerkind.ModelIDNamespace,
	thinking []modelinfo.ThinkingRule,
	cutoffs []modelinfo.CutoffRule,
	promptCache []PromptCacheRule,
) *CatalogRules {
	rules := NewCatalogRules(namespaces, thinking, cutoffs, promptCache)
	catalogRulesWriteMu.Lock()
	activeCatalogRules.Store(rules)
	modelinfo.StoreCatalogSnapshot(rules.model)
	catalogRulesWriteMu.Unlock()
	return rules
}

// RestoreCatalogRules restores a previously captured CatalogRules snapshot
// without discarding its model namespaces, thinking rules, or cutoffs.
func RestoreCatalogRules(prev *CatalogRules) {
	if prev == nil {
		prev = &CatalogRules{}
	}
	catalogRulesWriteMu.Lock()
	activeCatalogRules.Store(prev)
	modelinfo.StoreCatalogSnapshot(prev.modelSnapshot())
	catalogRulesWriteMu.Unlock()
}

// WithPromptCacheRules returns a derived immutable snapshot that replaces only
// the prompt-cache rules while preserving this generation's model snapshot.
func (r *CatalogRules) WithPromptCacheRules(promptCache []PromptCacheRule) *CatalogRules {
	return &CatalogRules{
		model:       r.modelSnapshot(),
		promptCache: ClonePromptCacheRules(promptCache),
	}
}

// ActiveCatalogRules returns the current immutable catalog-rules generation.
func ActiveCatalogRules() *CatalogRules {
	if cur := activeCatalogRules.Load(); cur != nil {
		return cur
	}
	return &CatalogRules{model: modelinfo.ActiveCatalogSnapshot()}
}

func (r *CatalogRules) modelSnapshot() *modelinfo.CatalogSnapshot {
	if r != nil && r.model != nil {
		return r.model
	}
	return modelinfo.ActiveCatalogSnapshot()
}

// ActiveNamespaces returns a defensive copy of this generation's active namespaces.
func (r *CatalogRules) ActiveNamespaces() []providerkind.ModelIDNamespace {
	return r.modelSnapshot().ActiveNamespaces()
}

// MatchThinkingRuleFor resolves model against this generation's thinking rules
// under a known provider namespace.
func (r *CatalogRules) MatchThinkingRuleFor(ns providerkind.ModelIDNamespace, model string) (modelinfo.ThinkingRule, bool) {
	return r.modelSnapshot().MatchThinkingRuleFor(ns, model)
}

// ResolveContinuationPolicyFor resolves the continuation policy against this
// generation under a known provider namespace.
func (r *CatalogRules) ResolveContinuationPolicyFor(ns providerkind.ModelIDNamespace, model string) modelinfo.ContinuationPolicy {
	return r.modelSnapshot().ResolveContinuationPolicyFor(ns, model)
}

// ResolveModelCutoffFor resolves the knowledge cutoff month against this
// generation under a known provider namespace.
func (r *CatalogRules) ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	return r.modelSnapshot().ResolveModelCutoffFor(ns, model)
}

// PromptCacheForModel resolves base for model against this generation's
// prompt-cache overrides without exposing the backing rule slice.
func (r *CatalogRules) PromptCacheForModel(base PromptCachePolicy, model string) PromptCachePolicy {
	if r == nil || len(r.promptCache) == 0 {
		return base
	}
	return base.ForModelIn(model, r.promptCache)
}
