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
	return PublishCatalogSnapshot(NewCatalogRules(namespaces, thinking, cutoffs, promptCache))
}

// PublishCatalogSnapshot atomically installs an immutable CatalogRules
// generation as the active process-wide snapshot.
func PublishCatalogSnapshot(rules *CatalogRules) *CatalogRules {
	if rules == nil {
		rules = &CatalogRules{}
	}
	catalogRulesWriteMu.Lock()
	activeCatalogRules.Store(rules)
	modelinfo.StoreCatalogSnapshot(rules.modelSnapshot())
	catalogRulesWriteMu.Unlock()
	return rules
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
