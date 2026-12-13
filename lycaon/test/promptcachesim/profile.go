package promptcachesim

import (
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
)

const (
	// AnthropicLookbackLimit is Claude's inclusive 20-position backward search window.
	AnthropicLookbackLimit = 20
	// AnthropicMaxSlots is the maximum cache breakpoints per direct Claude request.
	AnthropicMaxSlots = 4
)

// ResolvedProfile combines the catalog PromptCachePolicy (after ForModel),
// transport grammar, lookup semantics, legal marker positions, TTL rules,
// sourced token bounds, pricing schedule, and optional residency scenario.
type ResolvedProfile struct {
	RouteProfile           string
	Model                  string
	Policy                 providerprofile.PromptCachePolicy
	Grammar                Grammar
	Lookup                 LookupKind
	LookbackLimit          int
	CollapseLikeToolRuns   bool
	MaxSlots               int
	LegalLocations         []MarkerLocation
	DisallowThinkingMarker bool
	TTL                    TTLRules
	Bounds                 TokenBounds
	PriceSchedule          PriceSchedule
	Residency              *ResidencyScenario
	// AllowTopLevelVolatileTail is false by default (Decision 001): a top-level
	// marker covering a volatile tail is flagged as a violation.
	AllowTopLevelVolatileTail bool
}

// ResolveOption customizes a ResolvedProfile for test scenarios.
type ResolveOption func(*ResolvedProfile)

// WithPriceSchedule attaches an explicit or sourced PriceSchedule.
func WithPriceSchedule(s PriceSchedule) ResolveOption {
	return func(p *ResolvedProfile) { p.PriceSchedule = s }
}

// WithResidency attaches a named deterministic ResidencyScenario.
func WithResidency(r ResidencyScenario) ResolveOption {
	return func(p *ResolvedProfile) {
		copyR := r
		p.Residency = &copyR
	}
}

// WithTokenBounds overrides sourced min/max token bounds in tests.
func WithTokenBounds(b TokenBounds) ResolveOption {
	return func(p *ResolvedProfile) { p.Bounds = b }
}

// ResolveProfile resolves effective cache semantics from a providerprofile
// PromptCachePolicy, transport grammar, and target model ID.
func ResolveProfile(policy providerprofile.PromptCachePolicy, grammar Grammar, model string, opts ...ResolveOption) ResolvedProfile {
	effective := policy.ForModel(model)
	p := ResolvedProfile{
		RouteProfile:  effective.Profile,
		Model:         model,
		Policy:        effective,
		Grammar:       grammar,
		PriceSchedule: UnpricedSchedule("unspecified"),
	}
	switch grammar {
	case GrammarAnthropicMessages:
		resolveAnthropic(&p, effective, model)
	case GrammarBedrockConverse:
		resolveBedrock(&p, effective, model)
	case GrammarOpenAIChat:
		resolveOpenAI(&p, effective, model)
	case GrammarVertexGenerateContent:
		resolveAutomatic(&p, effective)
	case GrammarOllamaChat:
		resolveLocalKV(&p, effective)
	case GrammarNativeGen:
		p.Lookup = LookupNone
	default:
		p.Lookup = LookupNone
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&p)
		}
	}
	return p
}

func resolveAnthropic(p *ResolvedProfile, effective providerprofile.PromptCachePolicy, model string) {
	if effective.Mode == providerprofile.PromptCacheNone {
		p.Lookup = LookupNone
		return
	}
	p.Lookup = LookupExplicitLookback
	p.LookbackLimit = AnthropicLookbackLimit
	p.CollapseLikeToolRuns = true
	p.MaxSlots = AnthropicMaxSlots
	p.LegalLocations = []MarkerLocation{LocationTools, LocationSystem, LocationMessages}
	p.DisallowThinkingMarker = true
	p.TTL = TTLRules{
		ExplicitAllowed:     true,
		AllowedTTLs:         []time.Duration{5 * time.Minute, time.Hour},
		DefaultTTL:          5 * time.Minute,
		MonotonicDescending: true,
	}
	p.Bounds = claudeTokenBounds(model)
}

func resolveBedrock(p *ResolvedProfile, effective providerprofile.PromptCachePolicy, model string) {
	id := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(id, "amazon.nova-"):
		p.Lookup = LookupExplicitExact
		p.LookbackLimit = 0
		p.CollapseLikeToolRuns = false
		p.MaxSlots = providerwire.BedrockCacheCheckpointLimit
		// Bedrock Nova supports system and messages checkpoints (not toolConfig).
		p.LegalLocations = []MarkerLocation{LocationSystem, LocationMessages}
		p.TTL = TTLRules{
			ExplicitAllowed:    false,
			FixedTTL:           5 * time.Minute,
			DefaultTTL:         5 * time.Minute,
			BareCheckpointOnly: true,
		}
		p.Bounds = TokenBounds{
			MinEligible: 1000,
			MaxEligible: 20000,
			Known:       true,
			Source:      "aws-bedrock-nova-prompt-caching",
		}
	case effective.Mode == providerprofile.PromptCacheExplicitBreakpoints && strings.Contains(id, "anthropic.claude-"):
		p.Lookup = LookupExplicitLookback
		p.LookbackLimit = AnthropicLookbackLimit
		p.CollapseLikeToolRuns = true
		p.MaxSlots = providerwire.BedrockCacheCheckpointLimit
		p.LegalLocations = []MarkerLocation{LocationTools, LocationSystem, LocationMessages}
		p.DisallowThinkingMarker = true
		allowed := []time.Duration{5 * time.Minute, time.Hour}
		if effective.Lifetime.Standing.Duration() == 5*time.Minute && effective.Lifetime.History.Duration() == 5*time.Minute {
			allowed = []time.Duration{5 * time.Minute}
		} else if isBedrock5mOnlyClaude(id) {
			allowed = []time.Duration{5 * time.Minute}
		}
		p.TTL = TTLRules{
			ExplicitAllowed:     true,
			AllowedTTLs:         allowed,
			DefaultTTL:          5 * time.Minute,
			MonotonicDescending: true,
		}
		p.Bounds = claudeTokenBounds(id)
	case effective.Mode == providerprofile.PromptCacheAutomaticPrefix:
		resolveAutomatic(p, effective)
	default:
		p.Lookup = LookupNone
	}
}

func resolveOpenAI(p *ResolvedProfile, effective providerprofile.PromptCachePolicy, model string) {
	switch effective.Mode {
	case providerprofile.PromptCacheLocalKV:
		resolveLocalKV(p, effective)
		return
	case providerprofile.PromptCacheNone:
		p.Lookup = LookupNone
		return
	}
	p.Lookup = LookupAutomaticPrefix
	if effective.Marker != providerprofile.PromptCacheMarkerNone {
		p.MaxSlots = providerwire.OpenAIExplicitBreakpointLimit
		p.LegalLocations = []MarkerLocation{LocationSystem, LocationMessages}
	}
	id := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(id, "gpt-") || strings.HasPrefix(id, "o1") || strings.HasPrefix(id, "o3") || strings.HasPrefix(id, "o4") || strings.Contains(id, "openai/gpt-") {
		p.Bounds = TokenBounds{
			MinEligible: 1024,
			Known:       true,
			Source:      "openai-prompt-caching",
		}
	}
}

func resolveAutomatic(p *ResolvedProfile, effective providerprofile.PromptCachePolicy) {
	if effective.Mode == providerprofile.PromptCacheNone {
		p.Lookup = LookupNone
		return
	}
	p.Lookup = LookupAutomaticPrefix
}

func resolveLocalKV(p *ResolvedProfile, effective providerprofile.PromptCachePolicy) {
	if effective.Mode == providerprofile.PromptCacheNone {
		p.Lookup = LookupNone
		return
	}
	p.Lookup = LookupLocalKV
}

// AllowsLocation reports whether loc is a legal marker location for this profile.
func (p ResolvedProfile) AllowsLocation(loc MarkerLocation) bool {
	return slices.Contains(p.LegalLocations, loc)
}

// AllowsTTL reports whether ttl is allowed as an explicit TTL on this profile.
func (p ResolvedProfile) AllowsTTL(ttl time.Duration) bool {
	return slices.Contains(p.TTL.AllowedTTLs, ttl)
}

func isBedrock5mOnlyClaude(id string) bool {
	norm := normalizeClaudeModelID(id)
	return strings.Contains(norm, "claude-3-7-sonnet") || strings.Contains(norm, "claude-3-5-sonnet-20241022")
}

// normalizeClaudeModelID canonicalizes provider prefixes and dot/hyphen version
// aliases (e.g. claude-opus-4.6 == claude-opus-4-6) so equivalent catalog
// aliases always resolve to identical cache eligibility bounds.
func normalizeClaudeModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		id = id[idx+1:]
	}
	if idx := strings.LastIndex(id, "anthropic."); idx >= 0 {
		id = id[idx+len("anthropic."):]
	}
	return strings.ReplaceAll(id, ".", "-")
}

func claudeTokenBounds(model string) TokenBounds {
	id := normalizeClaudeModelID(model)
	switch {
	case strings.Contains(id, "claude-haiku-4-5") ||
		strings.Contains(id, "claude-opus-4-5") ||
		strings.Contains(id, "claude-opus-4-6"):
		return TokenBounds{MinEligible: 4096, Known: true, Source: "anthropic-prompt-caching"}
	case strings.Contains(id, "claude-sonnet-4-6") ||
		strings.Contains(id, "claude-3-5-haiku") ||
		strings.Contains(id, "claude-3-haiku"):
		return TokenBounds{MinEligible: 2048, Known: true, Source: "anthropic-prompt-caching"}
	case strings.Contains(id, "claude-sonnet-4-5") ||
		strings.Contains(id, "claude-sonnet-4") ||
		strings.Contains(id, "claude-opus-4-1") ||
		strings.Contains(id, "claude-opus-4") ||
		strings.Contains(id, "claude-3-7-sonnet") ||
		strings.Contains(id, "claude-3-5-sonnet") ||
		strings.Contains(id, "claude-3-opus"):
		return TokenBounds{MinEligible: 1024, Known: true, Source: "anthropic-prompt-caching"}
	default:
		return TokenBounds{Known: false}
	}
}
