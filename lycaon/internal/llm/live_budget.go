package llm

import (
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
)

// ContextLengthLookup returns a model's usable context window from a merged
// ModelEntry when known, without performing live HTTP discovery.
type ContextLengthLookup interface {
	ContextLength(provider, model string) int
}

// LocalProviderLookup optionally reports whether a provider ID represents a
// local inference endpoint.
type LocalProviderLookup interface {
	IsLocalProvider(provider string) bool
}

// ProviderNamespaceLookup optionally reports the declared model_id_namespace
// for a provider ID so ResolveTrueWindow strips only that provider's namespace.
type ProviderNamespaceLookup interface {
	ProviderNamespace(provider string) (modelinfo.ModelIDNamespace, bool)
}

func providerNamespace(provider string, lookup ContextLengthLookup) (modelinfo.ModelIDNamespace, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" || lookup == nil {
		return modelinfo.ModelIDNamespaceNone, false
	}
	if nl, ok := lookup.(ProviderNamespaceLookup); ok {
		return nl.ProviderNamespace(provider)
	}
	return modelinfo.ModelIDNamespaceNone, false
}

func isLocalProvider(provider string, lookup ContextLengthLookup) bool {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return false
	}
	if lookup != nil {
		if r, ok := lookup.(*Registry); ok {
			return isLocalRegistryProvider(r, provider)
		}
		if lp, ok := lookup.(LocalProviderLookup); ok {
			return lp.IsLocalProvider(provider)
		}
	}
	return false
}

// Resolve source labels for ResolveTrueWindow.
const (
	WindowResolveExplicit   = "explicit"
	WindowResolveModelEntry = "model_entry"
	WindowResolveMatchTable = "match_table"
	WindowResolveFallback   = "fallback"
)

// ResolveTrueWindow picks the model's physical usable context (true_window):
// an explicit window, then the model entry, the match table, and the fallback.
// No live HTTP.
func ResolveTrueWindow(policy ModelPolicy, lookup ContextLengthLookup, windows modelinfo.ModelContextWindows, cfg compaction.CompactionConfig) (trueWindow int, source string) {
	src := strings.TrimSpace(cfg.WindowSource)
	if src == "" {
		src = compaction.WindowSourceAuto
	}
	if src == compaction.WindowSourceExplicit && cfg.ModelContextWindow > 0 {
		return cfg.ModelContextWindow, WindowResolveExplicit
	}

	localModel := ""
	if lookup != nil {
		for _, tier := range (*nativegen.Runtime)(nil).ModelTiers() {
			if lookup.ContextLength(IncludedProviderID, tier.ID) > 0 {
				localModel = tier.ID
				break
			}
		}
	}
	coord := CoordinatorRefWithLocalDefault(policy, localModel)
	provider := strings.TrimSpace(coord.ProviderID)
	model := strings.TrimSpace(coord.Model)
	if lookup != nil && model != "" {
		if n := lookup.ContextLength(provider, model); n > 0 {
			return n, WindowResolveModelEntry
		}
	}
	if isLocalProvider(provider, lookup) {
		fb := windows.LocalFallbackTrueWindow
		if fb < 1 {
			fb = modelinfo.DefaultLocalFallbackTrueWindow
		}
		return fb, WindowResolveFallback
	}
	if ns, known := providerNamespace(provider, lookup); known {
		if n, ok := windows.LookupFor(ns, model); ok && n > 0 {
			return n, WindowResolveMatchTable
		}
	} else if n, ok := windows.Lookup(model); ok && n > 0 {
		return n, WindowResolveMatchTable
	}
	fb := windows.FallbackTrueWindow
	if fb < 1 {
		fb = modelinfo.DefaultFallbackTrueWindow
	}
	return fb, WindowResolveFallback
}

// ApplyLiveBudget sets CompactionConfig.ModelContextWindow to the live budget
// (min(true_window × live_budget_pct, max_live_budget_tokens), or the explicit window), re-derives token
// ceilings, and stamps MaxWorkerSummaryChars from ScaleLimitsFromTrueWindow
// unless an overlay already set a positive value.
func ApplyLiveBudget(cfg compaction.CompactionConfig, policy ModelPolicy, lookup ContextLengthLookup, windows modelinfo.ModelContextWindows) (compaction.CompactionConfig, SessionLimitFields, error) {
	trueWindow, _ := ResolveTrueWindow(policy, lookup, windows, cfg)

	overlayWorkerSummary := cfg.MaxWorkerSummaryChars
	// Limits that size prompt content follow the capped budget; a larger window
	// must not let one tool result or summary grow past what the budget assumes.
	sizingWindow := trueWindow

	src := strings.TrimSpace(cfg.WindowSource)
	if src == "" {
		src = compaction.WindowSourceAuto
	}
	if src == compaction.WindowSourceExplicit && cfg.ModelContextWindow > 0 {
		cfg.ModelContextWindow = trueWindow
	} else {
		pct := cfg.LiveBudgetPct
		if pct <= 0 {
			pct = compaction.DefaultLiveBudgetPct
		}
		maxLive := cfg.MaxLiveBudgetTokens
		if maxLive <= 0 {
			maxLive = compaction.DefaultMaxLiveBudgetTokens
		}
		cfg.ModelContextWindow = min(trueWindow*pct/100, maxLive)
		sizingWindow = min(trueWindow, maxLive*100/pct)
	}
	cfg.HardCeilingTokens = 0
	cfg.TargetTokens = 0
	normalized, err := compaction.NormalizeConfig(cfg)
	if err != nil {
		return compaction.CompactionConfig{}, SessionLimitFields{}, err
	}
	limits := ScaleLimitsFromTrueWindow(sizingWindow)
	limits.MaxCoordinatorLoopCycles = ScaleLimitsFromTrueWindow(trueWindow).MaxCoordinatorLoopCycles
	if overlayWorkerSummary > 0 {
		normalized.MaxWorkerSummaryChars = overlayWorkerSummary
	} else {
		normalized.MaxWorkerSummaryChars = limits.MaxWorkerSummaryChars
	}
	return normalized, limits, nil
}

// SessionLimitFields are session/compaction caps derived from a model's true_window.
type SessionLimitFields struct {
	MaxToolResultBytes       int
	MaxCoordinatorLoopCycles int
	MaxWorkerSummaryChars    int
}

// ScaleLimitsFromTrueWindow derives session/compaction limits from true_window.
// max(1, …) is arithmetic safety only — not a product minimum-window policy.
func ScaleLimitsFromTrueWindow(trueWindow int) SessionLimitFields {
	if trueWindow < 1 {
		trueWindow = 1
	}
	return SessionLimitFields{
		MaxToolResultBytes:       trueWindow * 2,
		MaxCoordinatorLoopCycles: max(1, trueWindow/1024),
		MaxWorkerSummaryChars:    max(1, trueWindow/16),
	}
}
