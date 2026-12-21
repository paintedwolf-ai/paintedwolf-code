// Package providerwire prepares shared message, image, tool, and cache projections for provider transports.
package providerwire

import (
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

// Explicit breakpoints each wire grammar accepts in one request. Anthropic and
// Bedrock Converse allow up to four explicit checkpoints; OpenAI explicit
// breakpoints allow up to three. The limit includes tool markers.
const (
	AnthropicExplicitBreakpointLimit = 4
	OpenAIExplicitBreakpointLimit    = 3
	BedrockCacheCheckpointLimit      = 4
)

// PromptCacheBreakpoint is one host-marked boundary a request caches up to.
type PromptCacheBreakpoint struct {
	// Index is the marked message's position in the request's messages.
	Index int
	Tier  api.PromptCacheTier
	// Lifetime is the lifetime the request sets on the boundary; zero leaves
	// the provider's default.
	Lifetime time.Duration
}

// PromptCacheProjection describes prompt-cache wire mutations.
type PromptCacheProjection struct {
	// Breakpoints lists the marked boundaries in message order.
	Breakpoints []PromptCacheBreakpoint
	// Marker is the per-part marker an automatic-prefix request places on
	// each boundary; explicit-breakpoint transports use their own.
	Marker providerprofile.PromptCacheMarker
	// PromptCacheKey identifies a reusable prefix. Empty omits it.
	PromptCacheKey string
	// PromptCacheRetention requests a cache lifetime when set.
	PromptCacheRetention string
	// SessionAffinityHeader and SessionAffinityValue carry optional affinity.
	SessionAffinityHeader string
	SessionAffinityValue  string
	// KeepAlive controls local model residency.
	KeepAlive string
	// BridgeConstraint records the typed prior-boundary bridge decision.
	BridgeConstraint BridgeConstraint
	// BridgeIndex is the message index of any emitted bridge checkpoint, or -1.
	BridgeIndex int
	// CoveredBoundaryID is the confirmed checkpoint within the current lookback.
	CoveredBoundaryID string
}

// ProjectPromptCache derives the cache controls one request sends from the
// provider's policy, refined for the routed model, and the model's catalog
// capabilities using the currently active catalog-rules generation.
func ProjectPromptCache(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, caps modelinfo.ModelCapabilities) PromptCacheProjection {
	return ProjectPromptCacheForRouteWith(providerprofile.ActiveCatalogRules(), "", req, policy, caps)
}

// ProjectPromptCacheWith derives the cache controls one request sends against
// one pinned catalog-rules generation.
func ProjectPromptCacheWith(rules *providerprofile.CatalogRules, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, caps modelinfo.ModelCapabilities) PromptCacheProjection {
	return ProjectPromptCacheForRouteWith(rules, "", req, policy, caps)
}

// ProjectPromptCacheForRoute derives the cache controls one request sends for a
// specific provider route ID so prior-boundary bridge lookups are isolated by
// route, model, agent, and credential namespace. Adapters with multi-block wire
// projections pass their ProjectedWirePosition sequence so lookback distance
// and bridge representability match the exact serialized wire blocks.
func ProjectPromptCacheForRoute(providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, caps modelinfo.ModelCapabilities, projected ...ProjectedWirePosition) PromptCacheProjection {
	return ProjectPromptCacheForRouteWith(providerprofile.ActiveCatalogRules(), providerID, req, policy, caps, projected...)
}

// ProjectPromptCacheForRouteWith derives the cache controls one request sends
// for a specific provider route ID against one pinned catalog-rules generation.
func ProjectPromptCacheForRouteWith(rules *providerprofile.CatalogRules, providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, caps modelinfo.ModelCapabilities, projected ...ProjectedWirePosition) PromptCacheProjection {
	if rules == nil {
		rules = providerprofile.ActiveCatalogRules()
	}
	policy = rules.PromptCacheForModel(policy, req.Model)
	switch policy.Mode {
	case providerprofile.PromptCacheExplicitBreakpoints:
		// Explicit checkpoints go only on standing and fitted-history
		// boundaries, never on the volatile tail.
		base := dedupeBreakpoints(promptCacheBreakpoints(req.Messages, policy.Lifetime))
		proj := PromptCacheProjection{Breakpoints: base, BridgeIndex: -1}
		if !policy.Bridge.Declared() {
			return proj
		}
		if len(base) > policy.Bridge.MaxSlots {
			base = prioritizeStandingAndHistory(base, policy.Bridge.MaxSlots)
			proj.Breakpoints = base
		}
		if prior, ok := globalPriorBoundaryStore.lookup(priorBoundaryScopeKey(providerID, req, policy), priorBoundaryNow()); ok {
			bridge := policy.Bridge
			plan := PlanCheckpointsWithBridge(BridgePlanInput{
				Messages:             req.Messages,
				ProjectedPositions:   projected,
				BaseBreakpoints:      base,
				MaxSlots:             bridge.MaxSlots,
				LookbackLimit:        bridge.Lookback,
				CollapseLikeToolRuns: bridge.CollapseToolRuns,
				PriorBoundaryID:      prior.BoundaryID,
				PriorPrefixDigest:    prior.PrefixDigest,
				Request:              &req,
				Policy:               policy,
				HistoryLifetime:      policy.Lifetime.History.Duration(),
				MinPrefixTokens:      bridge.MinPrefixTokens.Tokens,
				MaxPrefixTokens:      bridge.MaxPrefixTokens,
				PriorPrefixTokens:    prior.PrefixTokens,
			})
			proj.Breakpoints = plan.Breakpoints
			proj.BridgeConstraint = plan.Constraint
			proj.BridgeIndex = plan.BridgeIndex
			if plan.Constraint == BridgeWithinLookback {
				proj.CoveredBoundaryID = prior.BoundaryID
			}
		}
		return proj
	case providerprofile.PromptCacheAutomaticPrefix:
		var proj PromptCacheProjection
		if key := strings.TrimSpace(req.Debug.SessionID); key != "" {
			if policy.SessionKey {
				proj.PromptCacheKey = key
			}
			if h := strings.TrimSpace(policy.AffinityHeader); h != "" {
				proj.SessionAffinityHeader = h
				proj.SessionAffinityValue = key
			}
		}
		marker := policy.Marker
		if marker == providerprofile.PromptCacheMarkerCatalog {
			marker = providerprofile.PromptCacheMarkerNone
			if modelinfo.Supported(caps.PromptCaching) {
				marker = providerprofile.PromptCacheMarkerCacheControl
			}
		}
		if marker != providerprofile.PromptCacheMarkerNone {
			proj.Marker = marker
			proj.Breakpoints = dedupeBreakpoints(promptCacheBreakpoints(req.Messages, providerprofile.PromptCacheLifetime{}))
		}
		proj.PromptCacheRetention = policy.Retention
		return proj
	case providerprofile.PromptCacheLocalKV:
		return PromptCacheProjection{KeepAlive: policy.KeepAlive}
	default:
		return PromptCacheProjection{}
	}
}

// promptCacheBreakpoints lists the marked boundaries in order with the
// lifetime each tier takes. Providers call it on the messages they project,
// after any transform, so an index never drifts from its marked row.
func promptCacheBreakpoints(messages []api.Message, lifetime providerprofile.PromptCacheLifetime) []PromptCacheBreakpoint {
	var out []PromptCacheBreakpoint
	for i, m := range messages {
		if m.PromptCacheBreakpoint != api.PromptCacheTierNone {
			out = append(out, PromptCacheBreakpoint{Index: i, Tier: m.PromptCacheBreakpoint, Lifetime: lifetime.For(m.PromptCacheBreakpoint)})
		}
	}
	return out
}

// TrailingPromptCacheBreakpoints keeps the last max boundaries, which are the
// ones closest to the growing tail, when a transport allows fewer markers
// than the host placed.
func TrailingPromptCacheBreakpoints(breakpoints []PromptCacheBreakpoint, max int) []PromptCacheBreakpoint {
	if max <= 0 {
		return nil
	}
	if len(breakpoints) <= max {
		return breakpoints
	}
	return breakpoints[len(breakpoints)-max:]
}

// PromptCacheBreakpointSet reports each boundary by message index.
func PromptCacheBreakpointSet(breakpoints []PromptCacheBreakpoint) map[int]PromptCacheBreakpoint {
	set := make(map[int]PromptCacheBreakpoint, len(breakpoints))
	for _, bp := range breakpoints {
		if bp.Index >= 0 {
			set[bp.Index] = bp
		}
	}
	return set
}

// LifetimeToken spells a breakpoint lifetime the way explicit-breakpoint
// transports take it ("5m", "1h"); zero leaves the provider's default.
func LifetimeToken(d time.Duration) string {
	switch {
	case d <= 0:
		return ""
	case d%time.Hour == 0:
		return strings.TrimSuffix(d.String(), "0m0s")
	case d%time.Minute == 0:
		return strings.TrimSuffix(d.String(), "0s")
	default:
		return d.String()
	}
}

// NotePromptCacheUsage compares bounded, independent request scopes. Timing
// and failures prevent concurrent, expired, or incomplete calls being compared.
func NotePromptCacheUsage(providerID string, req modelcall.CompletionRequest, profile providerprofile.Profile, usage modelcall.TokenUsage, started time.Time, failed bool) {
	if strings.TrimSpace(req.Debug.SessionID) == "" {
		return
	}
	scope := PromptCacheScope(providerID, req.Model, req.Debug)
	policy := profile.PromptCache.ForModel(req.Model)
	observation := globalPromptCacheLedger.Observe(scope, req, policy, usage, started, time.Now().UTC(), failed)
	if err := ValidateBreakLedger(observation); err != nil {
		if observation.Alert == "" {
			observation.Alert = "break_ledger_invalid"
			observation.Warn = true
		}
		slog.Warn("prompt cache break ledger invariant",
			"provider_id", scope.ProviderID,
			"model", scope.Model,
			"purpose", scope.Purpose,
			"unattributed_edits", observation.UnattributedEdits,
			"written_tokens", observation.WrittenTokens,
		)
	}
	observability.LogPromptCacheObservability(observation)
}
