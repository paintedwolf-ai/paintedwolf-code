package modelinfo

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// ThinkingCapabilities declares native controls independently of host policy.
// A missing declaration is unknown, never a guessed low/medium/high ladder.
type ThinkingCapabilities struct {
	State         string               `yaml:"state" json:"state"`
	Efforts       []string             `yaml:"efforts,omitempty" json:"efforts,omitempty"`
	CanEnable     bool                 `yaml:"can_enable,omitempty" json:"can_enable,omitempty"`
	CanDisable    bool                 `yaml:"can_disable,omitempty" json:"can_disable,omitempty"`
	Budget        *ThinkingBudgetRange `yaml:"budget,omitempty" json:"budget,omitempty"`
	DefaultEffort string               `yaml:"default_effort,omitempty" json:"default_effort,omitempty"`
	Source        string               `yaml:"-" json:"source,omitempty"`
}

type ThinkingBudgetRange struct {
	Min int `yaml:"min" json:"min"`
	Max int `yaml:"max,omitempty" json:"max,omitempty"`
}

func (c *ThinkingCapabilities) Clone() *ThinkingCapabilities {
	if c == nil {
		return nil
	}
	out := *c
	out.Efforts = slices.Clone(c.Efforts)
	if c.Budget != nil {
		budget := *c.Budget
		out.Budget = &budget
	}
	return &out
}

func (c *ThinkingCapabilities) Validate() error {
	if c == nil {
		return nil
	}
	if c.State != "supported" && c.State != "unsupported" && c.State != "unknown" {
		return fmt.Errorf("unknown thinking capability state %q", c.State)
	}
	if c.State != "supported" && (len(c.Efforts) > 0 || c.CanEnable || c.CanDisable || c.Budget != nil || c.DefaultEffort != "") {
		return fmt.Errorf("thinking controls require supported state")
	}
	seen := make(map[string]bool)
	for _, effort := range c.Efforts {
		if !ValidReasoningToken(effort) || seen[effort] || effort == "none" || effort == "off" {
			return fmt.Errorf("invalid or duplicate thinking effort %q; disable uses can_disable", effort)
		}
		seen[effort] = true
	}
	if c.DefaultEffort != "" && !seen[c.DefaultEffort] {
		return fmt.Errorf("default thinking effort must be supported")
	}
	if c.Budget != nil && (c.Budget.Min <= 0 || c.Budget.Max != 0 && c.Budget.Max < c.Budget.Min) {
		return fmt.Errorf("thinking budget requires positive min and optional max >= min")
	}
	return nil
}

// ReasoningEffortLevels translates host intent into a protocol's named levels.
type ReasoningEffortLevels struct {
	Off    string `yaml:"off,omitempty"`
	Low    string `yaml:"low"`
	Medium string `yaml:"medium"`
	High   string `yaml:"high"`
}

func (levels ReasoningEffortLevels) Validate() error {
	if levels == (ReasoningEffortLevels{}) {
		return nil
	}
	if levels.Off != "" && !ValidReasoningToken(levels.Off) {
		return fmt.Errorf("reasoning effort off must be a protocol token")
	}
	for _, value := range []string{levels.Low, levels.Medium, levels.High} {
		if !ValidReasoningToken(value) {
			return fmt.Errorf("reasoning effort levels require low, medium, and high protocol tokens")
		}
	}
	return nil
}

func ValidReasoningToken(value string) bool {
	return value != "" && len(value) <= 32 && !strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	})
}

// ThinkStyle identifies a reasoning-control wire form.
type ThinkStyle string

const (
	// ThinkStyleNone: no reasoning control.
	ThinkStyleNone ThinkStyle = "none"
	// ThinkStyleEffortLevels: reasoning_effort (low|medium|high).
	ThinkStyleEffortLevels ThinkStyle = "effort_levels"
	// ThinkStyleThinkingType: thinking.type (enabled|disabled).
	ThinkStyleThinkingType ThinkStyle = "thinking_type"
	// ThinkStyleBooleanThink: boolean `think` toggle; level-aware models graduate it.
	ThinkStyleBooleanThink ThinkStyle = "boolean_think"
	// ThinkStyleBudgetTokens: thinking token budget.
	ThinkStyleBudgetTokens ThinkStyle = "budget_tokens"
	// ThinkStyleAdaptive combines adaptive reasoning with effort.
	ThinkStyleAdaptive ThinkStyle = "adaptive"
	// ThinkStyleReasoningObject uses one structured reasoning control.
	ThinkStyleReasoningObject ThinkStyle = "reasoning_object"
	// ThinkStyleReasoningToggle uses reasoning.enabled without effort levels.
	ThinkStyleReasoningToggle ThinkStyle = "reasoning_toggle"
)

// ContinuationPolicy selects how prior assistant reasoning replays on the wire.
type ContinuationPolicy string

const (
	// ContinuationPolicyDefault inherits the transport's replay scope.
	ContinuationPolicyDefault ContinuationPolicy = ""
	// ContinuationPolicyRetainBlocks replays prior reasoning blocks unchanged.
	ContinuationPolicyRetainBlocks ContinuationPolicy = "retain_blocks"
	// ContinuationPolicyRequireFields keeps required fields on replayed thinking blocks.
	ContinuationPolicyRequireFields ContinuationPolicy = "require_fields"
	// ContinuationPolicyStripReasoning omits prior reasoning from outbound requests.
	ContinuationPolicyStripReasoning ContinuationPolicy = "strip_reasoning"
	// ContinuationPolicyToolLoopOnly limits reasoning replay to the active tool loop.
	ContinuationPolicyToolLoopOnly ContinuationPolicy = "tool_loop_only"
)

// ThinkingRule maps exact model IDs or declared prefixes to a thinking wire
// style. Exact IDs win; otherwise the longest matching prefix wins.
type ThinkingRule struct {
	Controls *ThinkingCapabilities `yaml:"controls,omitempty"`
	// Models is a list of case-insensitive exact model IDs.
	Models []string `yaml:"models,omitempty"`
	// Prefixes is a list of case-insensitive model ID prefixes.
	Prefixes []string `yaml:"prefixes,omitempty"`
	// LegacyMatch captures the retired `match:` key when decoding local config
	// so local rules can be skipped with a settings diagnostic while shipped
	// catalogs refuse it at load.
	LegacyMatch []string `yaml:"match,omitempty"`
	// Style names a ThinkStyle constant value.
	Style string `yaml:"style"`
	// ContinuationPolicy names a ContinuationPolicy constant value.
	ContinuationPolicy string `yaml:"continuation_policy,omitempty"`
	// AlwaysOn marks families that reject disabling reasoning; drivers omit
	// the control instead of sending a disable.
	AlwaysOn bool `yaml:"always_on,omitempty"`
	// DefaultOn marks families where omitting the control enables reasoning.
	// A deliberate ThinkOff must therefore emit the protocol's disabled form.
	DefaultOn bool `yaml:"default_on,omitempty"`
	// EffortLevels maps host intent to the model's named reasoning levels.
	EffortLevels ReasoningEffortLevels `yaml:"effort_levels,omitempty"`
	// ReasoningMarkers declares the tags the family's template writes around
	// reasoning in the content channel, so a host can separate them from
	// visible text whatever transport served the model.
	ReasoningMarkers *ReasoningMarkers `yaml:"reasoning_markers,omitempty"`
}

// ReasoningMarkers are the literal open and close tags a model family writes
// around reasoning when a serving stack leaves it in the content channel.
type ReasoningMarkers struct {
	Open  string `yaml:"open"`
	Close string `yaml:"close"`
}

// DefaultReasoningMarkers are read for every model without markers of its
// own: the common chat-template tags, so an unlisted model's reasoning never
// reaches the transcript.
var DefaultReasoningMarkers = ReasoningMarkers{Open: "<think>", Close: "</think>"}

// ReasoningMarkersFor returns the tags to read from model's content channel
// under a known provider namespace: the matching rule's own when it declares
// some, otherwise the default.
func ReasoningMarkersFor(ns providerkind.ModelIDNamespace, model string) ReasoningMarkers {
	if rule, ok := MatchThinkingRuleFor(ns, model); ok && rule.ReasoningMarkers != nil {
		return *rule.ReasoningMarkers
	}
	return DefaultReasoningMarkers
}

// maxReasoningMarkerLen bounds a marker to a short literal tag.
const maxReasoningMarkerLen = 32

func (m *ReasoningMarkers) Validate() error {
	if m == nil {
		return nil
	}
	for name, tag := range map[string]string{"open": m.Open, "close": m.Close} {
		if tag == "" || len(tag) > maxReasoningMarkerLen || strings.TrimSpace(tag) != tag {
			return fmt.Errorf("reasoning_markers.%s must be a literal tag of at most %d bytes without surrounding whitespace", name, maxReasoningMarkerLen)
		}
	}
	if m.Open == m.Close {
		return fmt.Errorf("reasoning_markers open and close must differ")
	}
	return nil
}

// SetThinkingRules installs the active rule set (local rules first, then
// shipped — local overrides shipped on the same exact ID or prefix).
func SetThinkingRules(rules []ThinkingRule) {
	own := cloneThinkingRules(rules)
	modelRulesWriteMu.Lock()
	prev := activeModelRules.Load()
	next := &modelRulesSnapshot{thinking: own}
	if prev != nil {
		next.namespacesExplicit = prev.namespacesExplicit
		next.namespaces = prev.namespaces
	}
	activeModelRules.Store(next)
	modelRulesWriteMu.Unlock()
}

func ActiveThinkingRules() []ThinkingRule {
	if snap := activeModelRules.Load(); snap != nil {
		return snap.thinking
	}
	return nil
}

// ValidateThinkingRules rejects rules with retired match: keys, empty or
// duplicate IDs/prefixes, or invalid style/control fields.
func ValidateThinkingRules(rules []ThinkingRule) error {
	specs := make([]ModelIDRuleSpec, len(rules))
	for i, rule := range rules {
		specs[i] = ModelIDRuleSpec{
			Models:      rule.Models,
			Prefixes:    rule.Prefixes,
			LegacyMatch: rule.LegacyMatch,
		}
	}
	if err := ValidateModelRuleSet("model_thinking", specs); err != nil {
		return err
	}
	for i, rule := range rules {
		if err := rule.Controls.Validate(); err != nil {
			return fmt.Errorf("model_thinking[%d]: %w", i, err)
		}
		style, ok := ParseThinkStyle(rule.Style)
		if !ok {
			return fmt.Errorf("model_thinking[%d]: unknown style %q", i, rule.Style)
		}
		if rule.DefaultOn && style != ThinkStyleAdaptive {
			return fmt.Errorf("model_thinking[%d]: default_on requires adaptive style", i)
		}
		if _, ok := ParseContinuationPolicy(rule.ContinuationPolicy); !ok {
			return fmt.Errorf("model_thinking[%d]: unknown continuation_policy %q", i, rule.ContinuationPolicy)
		}
		if err := rule.EffortLevels.Validate(); err != nil {
			return fmt.Errorf("model_thinking[%d]: %w", i, err)
		}
		if err := rule.ReasoningMarkers.Validate(); err != nil {
			return fmt.Errorf("model_thinking[%d]: %w", i, err)
		}
	}
	return nil
}

func ParseContinuationPolicy(s string) (ContinuationPolicy, bool) {
	switch ContinuationPolicy(strings.ToLower(strings.TrimSpace(s))) {
	case ContinuationPolicyDefault:
		return ContinuationPolicyDefault, true
	case ContinuationPolicyRetainBlocks:
		return ContinuationPolicyRetainBlocks, true
	case ContinuationPolicyRequireFields:
		return ContinuationPolicyRequireFields, true
	case ContinuationPolicyStripReasoning:
		return ContinuationPolicyStripReasoning, true
	case ContinuationPolicyToolLoopOnly:
		return ContinuationPolicyToolLoopOnly, true
	default:
		return "", false
	}
}

// ResolveContinuationPolicyFor resolves the continuation policy under a known
// provider namespace.
func ResolveContinuationPolicyFor(ns providerkind.ModelIDNamespace, model string) ContinuationPolicy {
	if rule, ok := MatchThinkingRuleFor(ns, model); ok {
		if policy, ok := ParseContinuationPolicy(rule.ContinuationPolicy); ok {
			return policy
		}
	}
	return ContinuationPolicyDefault
}

// ResolveContinuationPolicy is the model-only fallback for callers without
// provider identity (such as wire replay projection).
func ResolveContinuationPolicy(model string) ContinuationPolicy {
	if rule, ok := MatchThinkingRule(model); ok {
		if policy, ok := ParseContinuationPolicy(rule.ContinuationPolicy); ok {
			return policy
		}
	}
	return ContinuationPolicyDefault
}

func ParseThinkStyle(s string) (ThinkStyle, bool) {
	switch ThinkStyle(strings.ToLower(strings.TrimSpace(s))) {
	case ThinkStyleNone:
		return ThinkStyleNone, true
	case ThinkStyleEffortLevels:
		return ThinkStyleEffortLevels, true
	case ThinkStyleThinkingType:
		return ThinkStyleThinkingType, true
	case ThinkStyleBooleanThink:
		return ThinkStyleBooleanThink, true
	case ThinkStyleBudgetTokens:
		return ThinkStyleBudgetTokens, true
	case ThinkStyleAdaptive:
		return ThinkStyleAdaptive, true
	case ThinkStyleReasoningObject:
		return ThinkStyleReasoningObject, true
	case ThinkStyleReasoningToggle:
		return ThinkStyleReasoningToggle, true
	default:
		return "", false
	}
}

// MatchThinkingRuleFor resolves model against active thinking rules under a
// known provider namespace.
func MatchThinkingRuleFor(ns providerkind.ModelIDNamespace, model string) (ThinkingRule, bool) {
	return MatchThinkingRuleInFor(ns, model, ActiveThinkingRules())
}

// MatchThinkingRuleInFor resolves model against rules under a known provider
// namespace using exact-ID then longest-prefix matching.
func MatchThinkingRuleInFor(ns providerkind.ModelIDNamespace, model string, rules []ThinkingRule) (ThinkingRule, bool) {
	return MatchModelRuleFor(ns, model, rules, func(r ThinkingRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	})
}

// MatchThinkingRule is the model-only fallback when no provider namespace is
// known; prefer MatchThinkingRuleFor whenever a provider or profile is known.
func MatchThinkingRule(model string) (ThinkingRule, bool) {
	snap := activeModelRules.Load()
	if snap == nil {
		return ThinkingRule{}, false
	}
	return matchModelRuleWithNamespaces(snap.activeNamespaces(), model, snap.thinking, func(r ThinkingRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	})
}

// MatchThinkingRuleIn resolves model against rules using model-only fallback
// namespace stripping.
func MatchThinkingRuleIn(model string, rules []ThinkingRule) (ThinkingRule, bool) {
	return MatchModelRule(model, rules, func(r ThinkingRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	})
}

// MatchThinkingRuleInWithNamespaces resolves model against rules using one
// pinned namespace list so callers read both tables from the same revision.
func MatchThinkingRuleInWithNamespaces(namespaces []providerkind.ModelIDNamespace, model string, rules []ThinkingRule) (ThinkingRule, bool) {
	return matchModelRuleWithNamespaces(namespaces, model, rules, func(r ThinkingRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	})
}
