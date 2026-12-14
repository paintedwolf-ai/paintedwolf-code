package llm

import (
	"slices"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// CatalogRevision pairs one validated, immutable modelinfo.CatalogSnapshot with
// the catalog's validated CapacityPolicy so correlated lookups observe a single
// published generation.
type CatalogRevision struct {
	Snapshot *modelinfo.CatalogSnapshot
	Capacity CapacityPolicy
}

var activeCatalogRevision atomic.Pointer[CatalogRevision]

func newCatalogRevision(snap *modelinfo.CatalogSnapshot, capacity CapacityPolicy) *CatalogRevision {
	capacity.HoldWaitMs = slices.Clone(capacity.HoldWaitMs)
	return &CatalogRevision{
		Snapshot: snap,
		Capacity: capacity,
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

// Namespaces returns a defensive copy of this revision's active namespaces.
func (r *CatalogRevision) Namespaces() []providerkind.ModelIDNamespace {
	if r == nil {
		return modelinfo.DeclaredModelIDNamespaces()
	}
	return r.Snapshot.ActiveNamespaces()
}

// MatchThinkingRule resolves model against this revision's thinking rules using
// this revision's namespace set.
func (r *CatalogRevision) MatchThinkingRule(model string) (modelinfo.ThinkingRule, bool) {
	if r == nil {
		return modelinfo.ThinkingRule{}, false
	}
	return r.Snapshot.MatchThinkingRule(model)
}

// MatchThinkingRuleFor resolves model against this revision's thinking rules
// under a known provider namespace.
func (r *CatalogRevision) MatchThinkingRuleFor(ns providerkind.ModelIDNamespace, model string) (modelinfo.ThinkingRule, bool) {
	if r == nil {
		return modelinfo.ThinkingRule{}, false
	}
	return r.Snapshot.MatchThinkingRuleFor(ns, model)
}

// ResolveModelCutoffFor resolves the knowledge cutoff month for model against
// this revision's cutoff rules under a known provider namespace.
func (r *CatalogRevision) ResolveModelCutoffFor(ns providerkind.ModelIDNamespace, model string) string {
	if r == nil {
		return ""
	}
	return r.Snapshot.ResolveModelCutoffFor(ns, model)
}

// PromptCacheForModel resolves the prompt-cache policy for model against this
// revision's prompt-cache rules.
func (r *CatalogRevision) PromptCacheForModel(base providerprofile.PromptCachePolicy, model string) providerprofile.PromptCachePolicy {
	if r == nil {
		return base
	}
	return base.ForModelSnapshot(r.Snapshot, model)
}
