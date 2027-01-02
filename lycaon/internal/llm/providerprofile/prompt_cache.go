package providerprofile

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromptCacheStyle is how a provider keeps a prompt prefix warm.
type PromptCacheStyle string

const (
	// PromptCacheExplicitBreakpoints caches up to host-marked boundaries,
	// each with a lifetime the request sets.
	PromptCacheExplicitBreakpoints PromptCacheStyle = "explicit_breakpoints"
	// PromptCacheAutomaticPrefix caches matching prefixes on its own; the
	// request can only help routing and, for some models, mark a boundary.
	PromptCacheAutomaticPrefix PromptCacheStyle = "automatic_prefix"
	// PromptCacheLocalKV reuses a local runner's KV state while the model
	// stays resident.
	PromptCacheLocalKV PromptCacheStyle = "local_kv"
	// PromptCacheNone keeps nothing between requests.
	PromptCacheNone PromptCacheStyle = "none"
)

// WireValue returns the provider metadata token. Zero maps to none.
func (s PromptCacheStyle) WireValue() string {
	if s == "" {
		return string(PromptCacheNone)
	}
	return string(s)
}

// Caches reports whether a prefix can outlive the request that wrote it.
func (s PromptCacheStyle) Caches() bool {
	switch s {
	case PromptCacheExplicitBreakpoints, PromptCacheAutomaticPrefix, PromptCacheLocalKV:
		return true
	default:
		return false
	}
}

func (s PromptCacheStyle) valid() bool {
	return s == PromptCacheNone || s.Caches()
}

// PromptCacheMarker is the per-part marker an automatic-prefix request puts
// on each host-marked boundary.
type PromptCacheMarker string

const (
	// PromptCacheMarkerNone sends no per-part marker.
	PromptCacheMarkerNone PromptCacheMarker = ""
	// PromptCacheMarkerBreakpoint sends prompt_cache_breakpoint.
	PromptCacheMarkerBreakpoint PromptCacheMarker = "prompt_cache_breakpoint"
	// PromptCacheMarkerCacheControl sends cache_control of type ephemeral.
	PromptCacheMarkerCacheControl PromptCacheMarker = "cache_control"
	// PromptCacheMarkerCatalog sends cache_control when the model catalog
	// reports prompt caching for the route, as a LiteLLM proxy does per
	// model; the proxy translates the marker for its upstream.
	PromptCacheMarkerCatalog PromptCacheMarker = "catalog"
)

func (m PromptCacheMarker) valid() bool {
	switch m {
	case PromptCacheMarkerNone, PromptCacheMarkerBreakpoint, PromptCacheMarkerCacheControl, PromptCacheMarkerCatalog:
		return true
	default:
		return false
	}
}

// PromptCacheResidency names how the host learns whether a local runner
// still holds the model, and with it the prefix.
type PromptCacheResidency string

const (
	// PromptCacheResidencyUnknown has no residency probe.
	PromptCacheResidencyUnknown PromptCacheResidency = ""
	// PromptCacheResidencyOllama reads Ollama's /api/ps.
	PromptCacheResidencyOllama PromptCacheResidency = "ollama"
)

// CacheDuration is a YAML duration such as 5m or 1h.
type CacheDuration time.Duration

// Duration returns the value as a time.Duration.
func (d CacheDuration) Duration() time.Duration { return time.Duration(d) }

// UnmarshalYAML parses a Go duration string.
func (d *CacheDuration) UnmarshalYAML(node *yaml.Node) error {
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("duration %q: %w", raw, err)
	}
	*d = CacheDuration(parsed)
	return nil
}

// MarshalYAML writes the Go duration string.
func (d CacheDuration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// PromptCacheLifetime is the lifetime an explicit-breakpoint request sets on
// each boundary. A hit refreshes it. The standing prefix changes rarely, so
// it can take a longer lifetime than history, which grows on every call.
type PromptCacheLifetime struct {
	Standing CacheDuration `yaml:"standing,omitempty"`
	History  CacheDuration `yaml:"history,omitempty"`
}

// For returns the lifetime of one boundary tier.
func (l PromptCacheLifetime) For(tier api.PromptCacheTier) time.Duration {
	if tier == api.PromptCacheTierStanding {
		return l.Standing.Duration()
	}
	return l.History.Duration()
}

// PromptCachePolicy is one provider's prompt-cache behavior: how it caches,
// what a request sends to help it, and how long an idle prefix survives.
type PromptCachePolicy struct {
	// Profile names the prompt_cache_profiles entry the policy came from.
	Profile string `yaml:"-"`
	// ModelIDNamespace is the provider kind's declared model ID prefix form,
	// stamped on load so ForModel strips only this provider's namespace.
	ModelIDNamespace providerkind.ModelIDNamespace `yaml:"-"`
	Mode             PromptCacheStyle              `yaml:"mode"`
	// SessionKey sends the session id as prompt_cache_key.
	SessionKey bool `yaml:"session_key,omitempty"`
	// AffinityHeader carries the session id so requests reach the replica
	// that holds the prefix.
	AffinityHeader string `yaml:"affinity_header,omitempty"`
	// Marker is the per-part boundary marker an automatic-prefix request sends.
	Marker PromptCacheMarker `yaml:"marker,omitempty"`
	// Retention is the prompt_cache_retention value to request.
	Retention string `yaml:"retention,omitempty"`
	// Lifetime is what an explicit-breakpoint request sets per boundary.
	Lifetime PromptCacheLifetime `yaml:"lifetime,omitempty"`
	// ColdAfter is how long an idle prefix probably survives when the
	// request sets no lifetime: the provider's documented or measured
	// figure. Zero means nothing is known, and idleness never marks the
	// prefix cold.
	ColdAfter CacheDuration `yaml:"cold_after,omitempty"`
	// KeepAlive asks a local runner to keep the model resident.
	KeepAlive string `yaml:"keep_alive,omitempty"`
	// Residency is the probe that tells whether a local runner still holds
	// the model.
	Residency PromptCacheResidency `yaml:"residency,omitempty"`
	// Bridge lets an explicit-breakpoint request mark an earlier cached
	// boundary the provider would otherwise no longer find. Without it no
	// bridge is placed.
	Bridge PromptCacheBridge `yaml:"bridge,omitempty"`
}

// PromptCacheBridge is what an explicit-breakpoint provider documents about
// finding an earlier cache entry.
type PromptCacheBridge struct {
	// MaxSlots is how many checkpoints one request may carry.
	MaxSlots int `yaml:"max_slots"`
	// Lookback is how many blocks the provider checks for an earlier entry,
	// counting the checkpoint's own block. Zero reads only an entry written
	// at exactly the checkpoint's position.
	Lookback int `yaml:"lookback"`
	// CollapseToolRuns counts adjacent tool blocks as one block.
	CollapseToolRuns bool `yaml:"collapse_tool_runs,omitempty"`
	// MinPrefixTokens is the shortest prefix the provider caches.
	MinPrefixTokens PrefixMinimum `yaml:"min_prefix_tokens"`
	// MaxPrefixTokens is the longest prefix the provider caches; zero means
	// no documented ceiling.
	MaxPrefixTokens int `yaml:"max_prefix_tokens,omitempty"`
}

// Declared reports whether the catalog states bridge facts.
func (b PromptCacheBridge) Declared() bool { return b != PromptCacheBridge{} }

func (b PromptCacheBridge) validate() error {
	if b.MaxSlots < 1 {
		return fmt.Errorf("bridge.max_slots must be at least 1")
	}
	if b.Lookback < 0 {
		return fmt.Errorf("bridge.lookback must not be negative")
	}
	if !b.MinPrefixTokens.stated() {
		return fmt.Errorf("bridge.min_prefix_tokens must be a token count or %q", prefixMinimumUnpublished)
	}
	if b.MaxPrefixTokens < 0 || (b.MaxPrefixTokens > 0 && b.MaxPrefixTokens < b.MinPrefixTokens.Tokens) {
		return fmt.Errorf("bridge.max_prefix_tokens must be zero or at least min_prefix_tokens")
	}
	return nil
}

const prefixMinimumUnpublished = "unpublished"

// PrefixMinimum is a provider's minimum cacheable prefix: a token count, or
// "unpublished" when the provider documents none. An unpublished minimum
// constrains nothing, because a provider ignores a checkpoint on a prefix too
// short to cache rather than rejecting the request.
type PrefixMinimum struct {
	Tokens      int
	Unpublished bool
}

func (m PrefixMinimum) stated() bool { return (m.Tokens > 0) != m.Unpublished }

// UnmarshalYAML reads a positive token count or "unpublished".
func (m *PrefixMinimum) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Value == prefixMinimumUnpublished {
		*m = PrefixMinimum{Unpublished: true}
		return nil
	}
	var tokens int
	if err := node.Decode(&tokens); err != nil || tokens < 1 {
		return fmt.Errorf("min_prefix_tokens %q: want a positive token count or %q", node.Value, prefixMinimumUnpublished)
	}
	*m = PrefixMinimum{Tokens: tokens}
	return nil
}

// MarshalYAML writes the token count or "unpublished".
func (m PrefixMinimum) MarshalYAML() (any, error) {
	if m.Unpublished {
		return prefixMinimumUnpublished, nil
	}
	return m.Tokens, nil
}

// StandingColdAfter is how long the standing prefix survives idle: the
// lifetime the request sets on it, else the declared figure. Zero is unknown.
func (p PromptCachePolicy) StandingColdAfter() time.Duration {
	if p.Mode == PromptCacheExplicitBreakpoints && p.Lifetime.Standing > 0 {
		return p.Lifetime.Standing.Duration()
	}
	return p.ColdAfter.Duration()
}

// Validate checks that each field fits the mode that reads it.
func (p PromptCachePolicy) Validate() error {
	if !p.Mode.valid() {
		return fmt.Errorf("unsupported mode %q", p.Mode)
	}
	if !p.Marker.valid() {
		return fmt.Errorf("unsupported marker %q", p.Marker)
	}
	switch p.Residency {
	case PromptCacheResidencyUnknown, PromptCacheResidencyOllama:
	default:
		return fmt.Errorf("unsupported residency %q", p.Residency)
	}
	if p.ColdAfter < 0 {
		return fmt.Errorf("cold_after must not be negative")
	}
	automatic := p.Mode == PromptCacheAutomaticPrefix
	explicit := p.Mode == PromptCacheExplicitBreakpoints
	local := p.Mode == PromptCacheLocalKV
	if !automatic && (p.SessionKey || strings.TrimSpace(p.AffinityHeader) != "" || p.Marker != PromptCacheMarkerNone || p.Retention != "") {
		return fmt.Errorf("session_key, affinity_header, marker, and retention need mode automatic_prefix")
	}
	if !local && (p.KeepAlive != "" || p.Residency != PromptCacheResidencyUnknown) {
		return fmt.Errorf("keep_alive and residency need mode local_kv")
	}
	if explicit {
		// A request either names both tiers' lifetimes or neither: a provider
		// that fixes the lifetime itself rejects a request that names one, and
		// cold_after then carries the provider's figure.
		if p.Lifetime != (PromptCacheLifetime{}) {
			for tier, lifetime := range map[string]CacheDuration{"standing": p.Lifetime.Standing, "history": p.Lifetime.History} {
				if !slices.Contains(explicitLifetimes, lifetime.Duration()) {
					return fmt.Errorf("lifetime.%s must be 5m or 1h", tier)
				}
			}
			// A longer-lived entry must precede a shorter one.
			if p.Lifetime.Standing < p.Lifetime.History {
				return fmt.Errorf("lifetime.standing must not be shorter than lifetime.history")
			}
			if p.ColdAfter != 0 {
				return fmt.Errorf("cold_after is the lifetime under mode explicit_breakpoints")
			}
		}
	} else if p.Lifetime != (PromptCacheLifetime{}) {
		return fmt.Errorf("lifetime needs mode explicit_breakpoints")
	}
	if p.Bridge.Declared() {
		if !explicit {
			return fmt.Errorf("bridge needs mode explicit_breakpoints")
		}
		if err := p.Bridge.validate(); err != nil {
			return err
		}
	}
	if p.Mode == PromptCacheNone && p.ColdAfter != 0 {
		return fmt.Errorf("cold_after needs a caching mode")
	}
	return nil
}

// explicitLifetimes are the breakpoint lifetimes explicit-breakpoint
// transports accept.
var explicitLifetimes = []time.Duration{5 * time.Minute, time.Hour}

// PromptCacheRule refines a profile for the models it matches. Exact model IDs
// win; otherwise the longest matching prefix wins. Its set fields replace the
// profile's.
type PromptCacheRule struct {
	// Profiles lists the prompt_cache_profiles names the rule refines.
	Profiles []string `yaml:"profiles"`
	// Exact matches full model IDs before namespace stripping.
	Exact modelinfo.DeviceSelector `yaml:"exact,omitempty"`
	// Models also matches namespace-stripped IDs.
	Models []string `yaml:"models,omitempty"`
	// Prefixes lists case-insensitive model ID prefixes.
	Prefixes []string `yaml:"prefixes,omitempty"`
	// LegacyMatch identifies unsupported substring rules in device settings.
	LegacyMatch modelinfo.DeviceSelector `yaml:"match,omitempty"`
	Mode        *PromptCacheStyle        `yaml:"mode,omitempty"`
	Marker      *PromptCacheMarker       `yaml:"marker,omitempty"`
	Retention   *string                  `yaml:"retention,omitempty"`
	Lifetime    *PromptCacheLifetime     `yaml:"lifetime,omitempty"`
	ColdAfter   *CacheDuration           `yaml:"cold_after,omitempty"`
	Bridge      *PromptCacheBridge       `yaml:"bridge,omitempty"`
	// MinPrefixTokens replaces only the bridge's minimum prefix, for model
	// families that share a provider's other bridge facts.
	MinPrefixTokens *PrefixMinimum `yaml:"min_prefix_tokens,omitempty"`
}

func (r PromptCacheRule) apply(p PromptCachePolicy) PromptCachePolicy {
	if r.Mode != nil && *r.Mode != p.Mode {
		// A new mode keeps none of the fields the profile set for its old one;
		// the rule's own fields below must fit the new mode.
		p = PromptCachePolicy{Profile: p.Profile, ModelIDNamespace: p.ModelIDNamespace, Mode: *r.Mode}
	}
	if r.Marker != nil {
		p.Marker = *r.Marker
	}
	if r.Retention != nil {
		p.Retention = *r.Retention
	}
	if r.Lifetime != nil {
		p.Lifetime = *r.Lifetime
	}
	if r.ColdAfter != nil {
		p.ColdAfter = *r.ColdAfter
	}
	if r.Bridge != nil {
		p.Bridge = *r.Bridge
	}
	if r.MinPrefixTokens != nil && p.Bridge.Declared() {
		p.Bridge.MinPrefixTokens = *r.MinPrefixTokens
	}
	return p
}

// ValidatePromptCache checks named profiles and the rules that refine them:
// every rule names known profiles, matches something, and yields a valid
// policy for each profile it names.
func ValidatePromptCache(profiles map[string]PromptCachePolicy, rules []PromptCacheRule) error {
	for name, policy := range profiles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("prompt_cache_profiles contains an empty name")
		}
		if err := policy.Validate(); err != nil {
			return fmt.Errorf("prompt_cache_profile %q: %w", name, err)
		}
	}
	specs := make([]modelinfo.ModelIDRuleSpec, len(rules))
	for i, rule := range rules {
		if len(rule.Profiles) == 0 {
			return fmt.Errorf("model_prompt_cache[%d]: profiles is required", i)
		}
		specs[i] = rule.ModelIDs()
		for _, name := range rule.Profiles {
			base, ok := profiles[name]
			if !ok {
				return fmt.Errorf("model_prompt_cache[%d]: unknown profile %q", i, name)
			}
			applied := rule.apply(base)
			if rule.MinPrefixTokens != nil && applied.Mode != PromptCacheExplicitBreakpoints {
				return fmt.Errorf("model_prompt_cache[%d] on %q: min_prefix_tokens needs mode explicit_breakpoints", i, name)
			}
			if err := applied.Validate(); err != nil {
				return fmt.Errorf("model_prompt_cache[%d] on %q: %w", i, name, err)
			}
		}
	}
	return modelinfo.ValidateModelRuleSet("model_prompt_cache", specs)
}

// RequirePromptCacheBridges checks that every explicit-breakpoint policy the
// shipped catalog can resolve, from a profile alone or through a rule,
// states its bridge facts.
func RequirePromptCacheBridges(profiles map[string]PromptCachePolicy, rules []PromptCacheRule) error {
	for name, policy := range profiles {
		if policy.Mode == PromptCacheExplicitBreakpoints && !policy.Bridge.Declared() {
			return fmt.Errorf("prompt_cache_profile %q: explicit_breakpoints needs a bridge", name)
		}
	}
	for i, rule := range rules {
		for _, name := range rule.Profiles {
			if policy := rule.apply(profiles[name]); policy.Mode == PromptCacheExplicitBreakpoints && !policy.Bridge.Declared() {
				return fmt.Errorf("model_prompt_cache[%d] on %q: explicit_breakpoints needs a bridge", i, name)
			}
		}
	}
	return nil
}

// ClonePromptCacheRules returns an immutable copy of rules for publication into
// the single catalog snapshot.
func ClonePromptCacheRules(rules []PromptCacheRule) []PromptCacheRule {
	if len(rules) == 0 {
		return nil
	}
	own := make([]PromptCacheRule, len(rules))
	for i, r := range rules {
		r.Profiles = append([]string(nil), r.Profiles...)
		r.Exact = slices.Clone(r.Exact)
		r.Models = append([]string(nil), r.Models...)
		r.Prefixes = append([]string(nil), r.Prefixes...)
		r.LegacyMatch = slices.Clone(r.LegacyMatch)
		r.Mode = clonePtr(r.Mode)
		r.Marker = clonePtr(r.Marker)
		r.Retention = clonePtr(r.Retention)
		r.Lifetime = clonePtr(r.Lifetime)
		r.ColdAfter = clonePtr(r.ColdAfter)
		r.Bridge = clonePtr(r.Bridge)
		r.MinPrefixTokens = clonePtr(r.MinPrefixTokens)
		own[i] = r
	}
	return own
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ForModel returns the policy one model gets: an exact model ID wins, else
// the longest matching prefix for this profile refines it. Only this policy's
// declared ModelIDNamespace is stripped.
func (p PromptCachePolicy) ForModel(model string) PromptCachePolicy {
	return ActiveCatalogRules().PromptCacheForModel(p, model)
}

// ForModelIn resolves the model's prompt-cache policy against one pinned rule
// table so correlated readers stay on a single catalog revision. A rule
// without its own bridge keeps the bridge the next matching rule gives this
// model, so a device or family rule changes only the fields it sets; its
// min_prefix_tokens, if any, replaces that bridge's minimum.
func (p PromptCachePolicy) ForModelIn(model string, rules []PromptCacheRule) PromptCachePolicy {
	type indexedRule struct {
		index int
		rule  PromptCacheRule
	}
	indexed := make([]indexedRule, len(rules))
	for i, r := range rules {
		indexed[i] = indexedRule{index: i, rule: r}
	}
	matched, ok := modelinfo.MatchModelRuleFor(p.ModelIDNamespace, model, indexed, func(r indexedRule) (modelinfo.ModelIDRuleSpec, bool) {
		return r.rule.ModelIDs(), slices.Contains(r.rule.Profiles, p.Profile)
	})
	if ok {
		out := matched.rule.apply(p)
		if matched.rule.Bridge != nil || out.Mode != PromptCacheExplicitBreakpoints {
			return out
		}
		remaining := make([]PromptCacheRule, 0, len(rules)-1)
		remaining = append(remaining, rules[:matched.index]...)
		remaining = append(remaining, rules[matched.index+1:]...)
		if next := p.ForModelIn(model, remaining); next.Mode == PromptCacheExplicitBreakpoints && next.Bridge.Declared() {
			out.Bridge = next.Bridge
		}
		if matched.rule.MinPrefixTokens != nil && out.Bridge.Declared() {
			out.Bridge.MinPrefixTokens = *matched.rule.MinPrefixTokens
		}
		return out
	}
	return p
}

func (r PromptCacheRule) ModelIDs() modelinfo.ModelIDRuleSpec {
	return modelinfo.ModelIDRuleSpec{Exact: r.Exact, Models: r.Models, Prefixes: r.Prefixes, LegacyMatch: r.LegacyMatch, Scopes: r.Profiles}
}
