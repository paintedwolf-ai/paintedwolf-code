package llm

import (
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
)

// ContextLengthLookup returns a model's usable context window from a merged
// ModelEntry when known, without performing live HTTP discovery.
type ContextLengthLookup interface {
	ContextLength(provider, model string) int
}

// ProviderNamespaceLookup optionally reports the declared model_id_namespace
// for a provider ID so ResolveTrueWindow strips only that provider's namespace.
type ProviderNamespaceLookup interface {
	ProviderNamespace(provider string) (providerkind.ModelIDNamespace, bool)
}

func providerNamespace(provider string, lookup ContextLengthLookup) (providerkind.ModelIDNamespace, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" || lookup == nil {
		return providerkind.ModelIDNamespaceNone, false
	}
	if nl, ok := lookup.(ProviderNamespaceLookup); ok {
		return nl.ProviderNamespace(provider)
	}
	return providerkind.ModelIDNamespaceNone, false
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
	if ns, known := providerNamespace(provider, lookup); known {
		if n, ok := windows.LookupFor(ns, model); ok && n > 0 {
			return n, WindowResolveMatchTable
		}
	} else if n, ok := windows.Lookup(model); ok && n > 0 {
		return n, WindowResolveMatchTable
	}
	return windows.FallbackTrueWindow, WindowResolveFallback
}

// SizingWindowForBudget computes sizingWindow = min(trueWindow, floor(maxLive * 100 / pct))
// with normalized positive policy values and overflow-safe exact integer arithmetic
// across both auto and explicit window modes.
func SizingWindowForBudget(trueWindow, liveBudgetPct, maxLiveBudgetTokens int) int {
	if trueWindow < 1 {
		trueWindow = 1
	}
	pct, maxLive := liveBudgetBounds(liveBudgetPct, maxLiveBudgetTokens)
	num := new(big.Int).Mul(big.NewInt(int64(maxLive)), big.NewInt(100))
	capVal := new(big.Int).Quo(num, big.NewInt(int64(pct)))
	if capVal.Sign() <= 0 {
		return 1
	}
	tw := big.NewInt(int64(trueWindow))
	if tw.Cmp(capVal) <= 0 || !capVal.IsInt64() || capVal.Int64() > int64(math.MaxInt) {
		return trueWindow
	}
	return int(capVal.Int64())
}

// liveBudgetBounds applies the compaction defaults to unset live budget
// policy values.
func liveBudgetBounds(pct, maxLive int) (int, int) {
	if pct <= 0 || maxLive <= 0 {
		def := compaction.DefaultCompactionConfig()
		if pct <= 0 {
			pct = def.LiveBudgetPct
		}
		if maxLive <= 0 {
			maxLive = def.MaxLiveBudgetTokens
		}
	}
	return pct, maxLive
}

// ApplyLiveBudget sets CompactionConfig.ModelContextWindow to the live budget
// (min(true_window × live_budget_pct, max_live_budget_tokens), or the explicit window), re-derives token
// ceilings, and caps MaxWorkerSummaryChars to the smaller of the derived ceiling
// from sizingWindow and any positive configured override.
func ApplyLiveBudget(cfg compaction.CompactionConfig, policy ModelPolicy, lookup ContextLengthLookup, windows modelinfo.ModelContextWindows) (compaction.CompactionConfig, SessionLimitFields, error) {
	trueWindow, _ := ResolveTrueWindow(policy, lookup, windows, cfg)

	overlayWorkerSummary := cfg.MaxWorkerSummaryChars
	pct, maxLive := liveBudgetBounds(cfg.LiveBudgetPct, cfg.MaxLiveBudgetTokens)
	// Content limits follow sizingWindow across both auto and explicit window
	// sources so a larger window cannot enlarge single tool results or summaries.
	sizingWindow := SizingWindowForBudget(trueWindow, pct, maxLive)

	src := strings.TrimSpace(cfg.WindowSource)
	switch src {
	case compaction.WindowSourceExplicit:
		if cfg.ModelContextWindow <= 0 {
			return compaction.CompactionConfig{}, SessionLimitFields{}, fmt.Errorf("compaction config: explicit window_source requires positive model_context_window")
		}
		cfg.ModelContextWindow = trueWindow
	case compaction.WindowSourceAuto:
		pct := cfg.LiveBudgetPct
		if pct <= 0 || pct > 100 {
			return compaction.CompactionConfig{}, SessionLimitFields{}, fmt.Errorf("compaction config: live_budget_pct must be between 1 and 100")
		}
		maxLive := cfg.MaxLiveBudgetTokens
		if maxLive <= 0 {
			return compaction.CompactionConfig{}, SessionLimitFields{}, fmt.Errorf("compaction config: max_live_budget_tokens must be positive")
		}
		num := new(big.Int).Mul(big.NewInt(int64(trueWindow)), big.NewInt(int64(pct)))
		scaled := new(big.Int).Quo(num, big.NewInt(100))
		maxLiveBig := big.NewInt(int64(maxLive))
		if scaled.Cmp(maxLiveBig) > 0 {
			scaled = maxLiveBig
		}
		if scaled.Sign() <= 0 {
			cfg.ModelContextWindow = 1
		} else {
			cfg.ModelContextWindow = int(scaled.Int64())
		}
		sizingWindow = SizingWindowForBudget(trueWindow, pct, maxLive)
	default:
		return compaction.CompactionConfig{}, SessionLimitFields{}, fmt.Errorf("compaction config: window_source must be %q or %q", compaction.WindowSourceAuto, compaction.WindowSourceExplicit)
	}
	cfg.HardCeilingTokens = 0
	cfg.TargetTokens = 0
	normalized, err := compaction.NormalizeConfig(cfg)
	if err != nil {
		return compaction.CompactionConfig{}, SessionLimitFields{}, err
	}
	limits := ScaleLimitsFromTrueWindow(sizingWindow)
	limits.MaxCoordinatorLoopCycles = ScaleLimitsFromTrueWindow(trueWindow).MaxCoordinatorLoopCycles
	if overlayWorkerSummary > 0 && overlayWorkerSummary < limits.MaxWorkerSummaryChars {
		normalized.MaxWorkerSummaryChars = overlayWorkerSummary
	} else {
		normalized.MaxWorkerSummaryChars = limits.MaxWorkerSummaryChars
	}
	return normalized, limits, nil
}

// CappedSessionLimits are the limits of any window whose live budget reaches
// cfg's cap: the defaults before a session resolves its model.
func CappedSessionLimits(cfg compaction.CompactionConfig) SessionLimitFields {
	pct, maxLive := liveBudgetShape(cfg)
	return ScaleLimitsFromTrueWindow(maxLive * 100 / pct)
}

// A fallback ConfigSource may supply a partial override. Fill missing fields
// from the validated bundle only when deriving pre-session limits.
func liveBudgetShape(cfg compaction.CompactionConfig) (pct, maxLive int) {
	pct, maxLive = cfg.LiveBudgetPct, cfg.MaxLiveBudgetTokens
	if pct <= 0 {
		pct = compaction.DefaultCompactionConfig().LiveBudgetPct
	}
	if maxLive <= 0 {
		maxLive = compaction.DefaultCompactionConfig().MaxLiveBudgetTokens
	}
	return pct, maxLive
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
	maxBytes := math.MaxInt
	if trueWindow <= math.MaxInt/2 {
		maxBytes = trueWindow * 2
	}
	return SessionLimitFields{
		MaxToolResultBytes:       maxBytes,
		MaxCoordinatorLoopCycles: max(1, trueWindow/1024),
		MaxWorkerSummaryChars:    max(1, trueWindow/16),
	}
}
