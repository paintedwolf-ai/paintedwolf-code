package promptcachesim

import (
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

const (
	// AnthropicLookbackLimit is Claude's inclusive 20-position backward search window.
	AnthropicLookbackLimit = 20
	// AnthropicMaxSlots is the maximum cache breakpoints per direct Claude request.
	AnthropicMaxSlots = 4
	// BedrockMaxCheckpoints is the maximum cache checkpoints per Converse request.
	BedrockMaxCheckpoints = 4
	// OpenAIMaxBreakpoints is the maximum explicit prompt cache breakpoints per
	// OpenAI-compatible request.
	OpenAIMaxBreakpoints = 3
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
	// AllowTopLevelVolatileTail is false by default: a top-level marker covering
	// a volatile tail is flagged as a violation.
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
	return resolveProfileEffective(policy.ForModel(model), grammar, model, opts...)
}

// ResolveProfileWithRules resolves effective cache semantics against an explicit
// prompt-cache rule slice without consulting process-wide catalog state.
func ResolveProfileWithRules(policy providerprofile.PromptCachePolicy, rules []providerprofile.PromptCacheRule, grammar Grammar, model string, opts ...ResolveOption) ResolvedProfile {
	return resolveProfileEffective(policy.ForModelIn(model, rules), grammar, model, opts...)
}

func resolveProfileEffective(effective providerprofile.PromptCachePolicy, grammar Grammar, model string, opts ...ResolveOption) ResolvedProfile {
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
	p.Bounds = claudeTokenBounds(model, false)
}

func resolveBedrock(p *ResolvedProfile, effective providerprofile.PromptCachePolicy, model string) {
	id := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(id, "amazon.nova-"):
		p.Lookup = LookupExplicitExact
		p.LookbackLimit = 0
		p.CollapseLikeToolRuns = false
		p.MaxSlots = BedrockMaxCheckpoints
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
		p.MaxSlots = BedrockMaxCheckpoints
		p.LegalLocations = []MarkerLocation{LocationTools, LocationSystem, LocationMessages}
		p.DisallowThinkingMarker = true
		allowed := []time.Duration{5 * time.Minute, time.Hour}
		if isBedrock5mOnlyClaude(id) {
			allowed = []time.Duration{5 * time.Minute}
		}
		p.TTL = TTLRules{
			ExplicitAllowed:     true,
			AllowedTTLs:         allowed,
			DefaultTTL:          5 * time.Minute,
			MonotonicDescending: true,
		}
		p.Bounds = claudeTokenBounds(id, true)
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
	case providerprofile.PromptCacheAutomaticPrefix, providerprofile.PromptCacheExplicitBreakpoints:
		p.Lookup = LookupAutomaticPrefix
		if effective.Marker != providerprofile.PromptCacheMarkerNone {
			p.MaxSlots = OpenAIMaxBreakpoints
			p.LegalLocations = []MarkerLocation{LocationSystem, LocationMessages}
		}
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

// normalizeClaudeModelID strips vendor and Bedrock prefixes. Version numbers
// keep the spelling the catalog's model rules use.
func normalizeClaudeModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		id = id[idx+1:]
	}
	if idx := strings.LastIndex(id, "anthropic."); idx >= 0 {
		id = id[idx+len("anthropic."):]
	}
	return id
}

// matchesClaudeVersion reports whether normalized id equals base exactly or
// starts with base followed by a valid date/version/route suffix (e.g.
// -20250514, -v1:0, -latest, :0, or the -0 alias of a family's first
// release), preventing near-match unsourced versions like claude-opus-4-7
// from matching claude-opus-4. A date may be cut short after its year, as
// the catalog names a family's dated snapshots.
func matchesClaudeVersion(id, base string) bool {
	if id == base {
		return true
	}
	if !strings.HasPrefix(id, base) {
		return false
	}
	rest := id[len(base):]
	if rest == "-latest" || rest == "-0" || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "-v") {
		return true
	}
	if !strings.HasPrefix(rest, "-20") {
		return false
	}
	digits := 1
	for digits < len(rest) && digits <= 8 && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	digits--
	if digits == len(rest)-1 {
		return digits >= 4
	}
	// A full -YYYYMMDD date may be followed by -vN:M or :N.
	return digits == 8 && (rest[9] == '-' || rest[9] == ':')
}

// claudeTokenBounds states each provider's published minimum cacheable
// prefix. Anthropic: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
// ("Cache limitations"). Bedrock publishes its own table, which differs for
// Opus 4.7: https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html
func claudeTokenBounds(model string, bedrock bool) TokenBounds {
	id := normalizeClaudeModelID(model)
	// Strip region prefix like us. or eu. if present before anthropic.
	if idx := strings.Index(id, "claude-"); idx > 0 {
		id = id[idx:]
	}
	minimum := func(tokens int) TokenBounds {
		source := "anthropic-prompt-caching"
		if bedrock {
			source = "aws-bedrock-prompt-caching"
		}
		return TokenBounds{MinEligible: tokens, Known: true, Source: source}
	}
	named := func(bases ...string) bool {
		for _, base := range bases {
			if matchesClaudeVersion(id, base) {
				return true
			}
		}
		return false
	}
	switch {
	case named("claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
		"claude-opus-5", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"):
		return minimum(512)
	case bedrock && named("claude-opus-4-7"):
		return minimum(4096)
	case named("claude-opus-4-6", "claude-opus-4-5", "claude-haiku-4-5"):
		return minimum(4096)
	case named("claude-opus-4-7", "claude-mythos-preview", "claude-3-5-haiku", "claude-3-haiku"):
		return minimum(2048)
	case named("claude-opus-4-8", "claude-sonnet-5", "claude-sonnet-4-6", "claude-sonnet-4-5",
		"claude-sonnet-4", "claude-opus-4-1", "claude-opus-4",
		"claude-3-7-sonnet", "claude-3-5-sonnet", "claude-3-opus"):
		return minimum(1024)
	default:
		return TokenBounds{Known: false}
	}
}
