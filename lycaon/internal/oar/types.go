package oar

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// Kind is the formal OAR rule tier.
type Kind string

const (
	KindSchema    Kind = oarcore.KindSchema
	KindPolicy    Kind = oarcore.KindPolicy
	KindInvariant Kind = oarcore.KindInvariant
	KindDetector  Kind = oarcore.KindDetector
)

var kindOrder = func() map[Kind]int {
	order := make(map[Kind]int)
	for i, name := range oarcore.RuleKinds() {
		order[Kind(name)] = i
	}
	return order
}()

// OnFireAction is the closed declared-effect vocabulary (schema SSOT).
type OnFireAction string

const (
	OnFireIncrementCounter OnFireAction = "increment_counter"
	OnFireResetCounter     OnFireAction = "reset_counter"
	OnFirePublishEvent     OnFireAction = "publish_event"
	OnFireIncrementBreaker OnFireAction = "increment_breaker"
	OnFireResetBreaker     OnFireAction = "reset_breaker"
)

// Selector narrows a rule to a subset of the occurrences of its anchor. Each
// clause is named by a fact and matches by set membership; clauses are
// conjunctive, and an omitted clause is permissive ([OAR-SEL-3]).
// An unknown clause name is a load error ([OAR-SEL-7]).
type Selector map[string][]string

// Clauses returns the clause names in sorted order, for stable diagnostics.
func (s Selector) Clauses() []string {
	out := make([]string, 0, len(s))
	for name := range s {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// References holds interop taxonomy tags (telemetry/docs only).
type References struct {
	OWASPLLM   []string `yaml:"owasp_llm,omitempty" json:"owasp_llm,omitempty"`
	MITREAtlas []string `yaml:"mitre_atlas,omitempty" json:"mitre_atlas,omitempty"`
}

// DetectorRef delegates condition to the detector seam (kind: detector).
type DetectorRef struct {
	Ref string `yaml:"ref" json:"ref"`
}

// Tier identifies rule provenance.
type Tier string

const (
	TierBuiltin Tier = "builtin"
	TierPack    Tier = "pack"
)

// ValidateTier checks rule provenance.
func ValidateTier(t Tier) error {
	switch t {
	case TierBuiltin, TierPack:
		return nil
	default:
		return fmt.Errorf("unknown rule-pack tier %q", t)
	}
}

// Copy is a rule's presentation text. No member of it may affect selection,
// evaluation, ordering, precedence, or the returned decision ([OAR-DOC-18],
// [OAR-COPY-6]).
type Copy struct {
	Title   string `yaml:"title,omitempty" json:"title,omitempty"`
	What    string `yaml:"what,omitempty" json:"what,omitempty"`
	Cause   string `yaml:"cause,omitempty" json:"cause,omitempty"`
	Why     string `yaml:"why,omitempty" json:"why,omitempty"`
	Fix     string `yaml:"fix,omitempty" json:"fix,omitempty"`
	Instead string `yaml:"instead,omitempty" json:"instead,omitempty"`
	Message string `yaml:"message,omitempty" json:"message,omitempty"`
}

// Rule is one parsed OAR document.
type Rule struct {
	document *oarcore.Rule
	raw      map[string]any // the authored document
	// Disabled is set by operator configuration, never by the document.
	Disabled    bool
	SpecVersion string // the document's spec_version ([OAR-DOC-3])
	ID          string
	// Code is the declared code the rule raises: the policy row it is
	// compiled from.
	Code      policycode.Code
	Namespace string // publisher scope; empty means the loading host's own
	// RequiresFacts are the facts and functions the rule reads beyond the core
	// tier ([OAR-DOC-22]).
	RequiresFacts []string
	// ReadsList reports that the rule reads a list, so its data must state how
	// much of that list it holds.
	ReadsList bool
	Severity  string
	Title     string
	Kind      Kind
	// Anchor is the host-resolved lifecycle moment.
	Anchor      string
	Selector    Selector
	When        string
	Flow        []string
	Effect      oarcore.Effect
	Enforcement string
	Mandatory   bool
	OnError     string
	// errorTarget is the substitute resolved at load.
	errorTarget *Rule
	OnFire      []OnFireAction
	References  References
	Detector    *DetectorRef
	Copy        Copy

	// Audience narrows the tool profiles that can receive this rule when the
	// anchor and selector are broader than its `when` condition. Empty means
	// the anchor and selector decide.
	Audience []string
	// NextSteps is the host catalog entry for this rule. It never reaches a decision.
	NextSteps *NextSteps
	// Scenarios are the authored conformance fixtures for this rule.
	Scenarios []guidance.ScenarioEntry

	// Category records x-paintedwolf-category from the rule document.
	Category string
	// Emit is the provenance channel the rendering uses.
	Emit   string
	Tier   Tier   // provenance: builtin | project | pack
	Source string // path or pack name
}

// Decision is the engine outcome for one occurrence ([OAR-EVAL-6]).
type Decision struct {
	Effect oarcore.Effect
	Code   policycode.Code
	// Category records x-paintedwolf-category from the rule document (informational, advisory, recoverable, etc.).
	Category string
	// Emit records x-paintedwolf-emit from the rule document (e.g., guard:source_nav).
	Emit string
	// ReadsList records that the rule reads a list of strings.
	ReadsList bool
	// Rule is the qualified identifier ([OAR-DOC-22]): namespace/id, or the
	// bare id when the document has no namespace.
	Rule   string
	Data   map[string]any
	OnFire []OnFireAction
	// Copy is the rendered copy of the rule whose identifiers this decision
	// carries ([OAR-COPY-7]). Substitution does not change the decision
	// ([OAR-COPY-6], [OAR-DOC-18]).
	Copy map[string]string
	// EmittedCopyValues records sealed hostsyntax.Encoded values and their exact
	// byte spans [Start, End) interpolated into each Copy field, populated only
	// while output observation is active.
	EmittedCopyValues map[string][]pongoplain.EmittedValue
	// EmittedCopyDynamicSpans records the exact dynamic interpolation spans
	// [Start, End) within each rendered Copy field so downstream audits
	// distinguish authored policy YAML text from dynamic substitutions.
	EmittedCopyDynamicSpans map[string][]pongoplain.ByteSpan
	// NextStepsErr reports steps left out because their facts could not be assembled.
	NextStepsErr error
}

// RaisedCode returns the code the decision raises. A block takes effect
// whether or not its rule carries a code: one built outside the policy loader
// may carry none, and it then raises the generic rule denial.
func (d Decision) RaisedCode() policycode.Code {
	if d.Code.IsZero() && d.Effect == oarcore.EffectBlock {
		return policycode.ApprovalRuleDenied
	}
	return d.Code
}

// RuleSet is the loaded + validated rules indexed for Emit ordering.
type RuleSet struct {
	byID        map[string]*Rule
	byOn        map[string][]*Rule
	ordered     []*Rule
	hints       []*oarcore.Hint
	hintsByCode map[string]*oarcore.Hint
}

// NewRuleSet indexes rules by id and on-anchor with Emit ordering.
func NewRuleSet(rules []*Rule) *RuleSet {
	rs := &RuleSet{
		byID: make(map[string]*Rule, len(rules)),
		byOn: make(map[string][]*Rule),
	}
	ordered := append([]*Rule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		oa, ob := kindOrder[a.Kind], kindOrder[b.Kind]
		if oa != ob {
			return oa < ob
		}
		// [OAR-EVAL-1] then id, then namespace with an absent namespace first,
		// compared by code point (UTF-8 byte order agrees).
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.Namespace < b.Namespace
	})
	for _, r := range ordered {
		rs.byID[r.Qualified()] = r
		rs.byOn[r.Anchor] = append(rs.byOn[r.Anchor], r)
	}
	rs.ordered = ordered
	return rs
}

// Get returns a rule by bare id or qualified identifier.
func (rs *RuleSet) Get(id string) (*Rule, bool) {
	if rs == nil {
		return nil, false
	}
	r, ok := rs.byID[id]
	return r, ok
}

// RejectDuplicateIdentities refuses a set that contains two rules with the
// bindErrorSubstitutes binds each on_error substitute to the rule it names in
// the same namespace, whose copy the substituted block carries ([OAR-OPS-4]).
// The rule-set check has already refused a substitute that names no rule.
func bindErrorSubstitutes(rs *RuleSet) {
	for _, r := range rs.All() {
		r.errorTarget = nil
		if want := errorSubstitute(r); want != "" {
			r.errorTarget, _ = rs.Get(want)
		}
	}
}

// errorSubstitute is the qualified identifier a rule's on_error substitutes,
// or empty when on_error is fail_closed or fail_open.
func errorSubstitute(r *Rule) string {
	want := strings.TrimSpace(r.OnError)
	switch want {
	case "", "fail_closed", "fail_open":
		return ""
	}
	return oarcore.Identity(r.Namespace, want)
}

// OnAnchor returns rules bound to anchor id in Emit order.
func (rs *RuleSet) OnAnchor(anchor string) []*Rule {
	if rs == nil {
		return nil
	}
	return rs.byOn[anchor]
}

// All returns every rule in Emit order.
func (rs *RuleSet) All() []*Rule {
	if rs == nil {
		return nil
	}
	return rs.ordered
}

// Len returns the rule count.
func (rs *RuleSet) Len() int {
	if rs == nil {
		return 0
	}
	return len(rs.ordered)
}

func (rs *RuleSet) setHints(hints []*oarcore.Hint) {
	if rs == nil {
		return
	}
	rs.hints = append([]*oarcore.Hint(nil), hints...)
	if len(rs.hints) == 0 {
		rs.hintsByCode = nil
		return
	}
	rs.hintsByCode = make(map[string]*oarcore.Hint, len(rs.hints))
	for _, h := range rs.hints {
		if h != nil && h.ID != "" {
			rs.hintsByCode[h.ID] = h
		}
	}
}

// Hints returns the loaded OAR hint documents in this rule set.
func (rs *RuleSet) Hints() []*oarcore.Hint {
	if rs == nil || len(rs.hints) == 0 {
		return nil
	}
	return append([]*oarcore.Hint(nil), rs.hints...)
}

// Hint returns a loaded OAR hint document by its raised code.
func (rs *RuleSet) Hint(code string) (*oarcore.Hint, bool) {
	if rs == nil || len(rs.hintsByCode) == 0 {
		return nil, false
	}
	h, ok := rs.hintsByCode[strings.TrimSpace(code)]
	return h, ok
}

// HintMessage returns the static message copy for code when registered and non-empty.
func (rs *RuleSet) HintMessage(code string) (string, bool) {
	h, ok := rs.Hint(code)
	if !ok || h == nil {
		return "", false
	}
	msg := strings.TrimSpace(h.Copy["message"])
	if msg == "" {
		return "", false
	}
	return msg, true
}

// RenderHint returns a registered hint's static message, or the bare code when
// unregistered ([OAR-HINT-4]). found is true only when a registered hint supplied
// non-empty message copy.
func (rs *RuleSet) RenderHint(code string) (text string, found bool) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", false
	}
	if msg, ok := rs.HintMessage(code); ok {
		return msg, true
	}
	return code, false
}

// ParseOnFire parses a closed on_fire action string.
func ParseOnFire(s string) (OnFireAction, error) {
	a := OnFireAction(strings.TrimSpace(s))
	switch a {
	case OnFireIncrementCounter, OnFireResetCounter, OnFirePublishEvent, OnFireIncrementBreaker, OnFireResetBreaker:
		return a, nil
	default:
		return "", fmt.Errorf("unknown on_fire action %q", s)
	}
}
