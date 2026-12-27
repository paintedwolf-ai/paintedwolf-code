// Package guidance loads and projects the hint registry.
package guidance

import (
	"maps"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/pkg/api"

	"gopkg.in/yaml.v3"
)

// HintConfig is the on-disk hint_codes YAML shape.
type HintConfig struct {
	HintCodes map[string]HintEntry `yaml:"hint_codes"`
}

// Clone copies the code map; slices and maps inside each entry stay shared.
func (c *HintConfig) Clone() *HintConfig {
	if c == nil {
		return nil
	}
	return &HintConfig{HintCodes: maps.Clone(c.HintCodes)}
}

// EvidenceCheckMeta returns a declared UI label and check id, or false when absent.
func (c *HintConfig) EvidenceCheckMeta(code string) (label, id string, ok bool) {
	if c == nil {
		return "", "", false
	}
	entry, found := c.HintCodes[strings.TrimSpace(code)]
	if !found || entry.Evidence == nil {
		return "", "", false
	}
	return entry.Evidence.UILabel, entry.Evidence.UICheckID, true
}

// IsInSessionRetry reports whether an evidence grounding code is declared
// eligible for in-session citation grounding retries (worker finalize or coordinator closeout).
func (c *HintConfig) IsInSessionRetry(code string) bool {
	if c == nil {
		return false
	}
	entry, ok := c.HintCodes[strings.TrimSpace(code)]
	return ok && entry.Evidence != nil && entry.Evidence.InSessionRetry
}

// InSessionRetryCodes returns evidence grounding codes declared eligible for
// in-session citation grounding retries, sorted for stable comparison.
func (c *HintConfig) InSessionRetryCodes() []string {
	if c == nil {
		return nil
	}
	var out []string
	for code, entry := range c.HintCodes {
		if entry.Evidence != nil && entry.Evidence.InSessionRetry {
			out = append(out, code)
		}
	}
	sort.Strings(out)
	return out
}

// HintEntry holds rule metadata and its normalized presentation fields.
type HintEntry struct {
	Emit     string        `yaml:"x-paintedwolf-emit,omitempty"`
	Effect   string        `yaml:"effect,omitempty"`
	Anchor   string        `yaml:"on,omitempty"`
	Tools    []string      `yaml:"tools,omitempty"`
	Message  string        `yaml:"message,omitempty"`
	What     string        `yaml:"what,omitempty"`
	Cause    string        `yaml:"cause,omitempty"`
	Why      string        `yaml:"why,omitempty"`
	Fix      string        `yaml:"fix,omitempty"`
	Instead  string        `yaml:"instead,omitempty"`
	Evidence *EvidenceMeta `yaml:"x-paintedwolf-evidence,omitempty"`
	// UIVisibility is the result visibility the registry derived from the
	// code's declared category, severity and emit channel.
	UIVisibility  api.ToolResultUiVisibility `yaml:"-"`
	HintEntryRule `yaml:",inline"`
}

// HintEntryRule holds rule identity, classification, and scenario fields.
type HintEntryRule struct {
	ID                string          `yaml:"id,omitempty"`
	Title             string          `yaml:"title,omitempty"`
	Kind              string          `yaml:"kind,omitempty"`
	Category          string          `yaml:"x-paintedwolf-category,omitempty"`
	Severity          string          `yaml:"severity,omitempty"`
	When              string          `yaml:"when,omitempty"`
	DraftOutcomeLabel string          `yaml:"draft_outcome_label,omitempty"`
	ContextSchema     map[string]any  `yaml:"x-paintedwolf-context-schema,omitempty"`
	Scenarios         []ScenarioEntry `yaml:"x-paintedwolf-scenarios,omitempty"`
	Selector          map[string]any  `yaml:"selector,omitempty"`
	HintEntryPolicy   `yaml:",inline"`
}

// HintEntryPolicy holds OAR rule execution and dependency fields.
type HintEntryPolicy struct {
	SpecVersion         string         `yaml:"spec_version,omitempty"`
	Enforcement         string         `yaml:"enforcement,omitempty"`
	Mandatory           bool           `yaml:"mandatory,omitempty"`
	OnError             string         `yaml:"on_error,omitempty"`
	OnFire              []string       `yaml:"on_fire,omitempty"`
	Flow                []string       `yaml:"flow,omitempty"`
	References          map[string]any `yaml:"references,omitempty"`
	Detector            map[string]any `yaml:"detector,omitempty"`
	RequiresFacts       []string       `yaml:"requires_facts,omitempty"`
	HintEntryExtensions `yaml:",inline"`
}

// HintEntryExtensions holds this host's x-paintedwolf- fields.
type HintEntryExtensions struct {
	Status    string `yaml:"x-paintedwolf-status,omitempty"`
	Successor string `yaml:"x-paintedwolf-successor,omitempty"`
	// XAudience limits the tool profiles that can receive this rule.
	XAudience []string `yaml:"x-paintedwolf-audience,omitempty"`
	// ReviewIdentity names the detail fields that identify one diagnostic of
	// this code when a review repair is compared with the previous attempt.
	ReviewIdentity []string `yaml:"x-paintedwolf-review-identity,omitempty"`
	// Reasons holds the words for each value of the reason this code carries.
	Reasons *oarcopy.ReasonTable `yaml:"x-paintedwolf-reasons,omitempty"`
}

// flatUnitMetadata is the host metadata of a copy-only unit, which is not an
// OAR document and keeps plain field names.
type flatUnitMetadata struct {
	Emit          string          `yaml:"emit"`
	Category      string          `yaml:"category"`
	Evidence      *EvidenceMeta   `yaml:"evidence"`
	ContextSchema map[string]any  `yaml:"context_schema"`
	Scenarios     []ScenarioEntry `yaml:"scenarios"`
}

// UnmarshalYAML decodes a policy unit into its normalized shape. An OAR
// document carries host metadata under x-paintedwolf- names; a copy-only unit
// under plain names.
func (e *HintEntry) UnmarshalYAML(node *yaml.Node) error {
	type hintAlias HintEntry
	var raw hintAlias
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*e = HintEntry(raw)
	if !e.IsOAR() {
		var flat flatUnitMetadata
		if err := node.Decode(&flat); err != nil {
			return err
		}
		e.Emit, e.Category, e.Evidence, e.ContextSchema, e.Scenarios = flat.Emit, flat.Category, flat.Evidence, flat.ContextSchema, flat.Scenarios
	}
	if tools := stringList(e.Selector["tools"]); len(tools) > 0 {
		e.Tools = tools
	}
	return nil
}

// IsOAR reports whether the unit is an Open Agent Rules document.
func (e HintEntry) IsOAR() bool { return strings.TrimSpace(e.SpecVersion) != "" }

// Operations are the paintedwolf.operation values the rule's condition
// requires: the bound native operation beneath command, or the structured tool
// of that name.
func (e HintEntry) Operations() []string {
	return oarcore.ConjunctValues(e.When, "paintedwolf.operation")
}

func stringList(v any) []string {
	items, ok := v.([]any)
	if !ok {
		if already, isStrings := v.([]string); isStrings {
			return append([]string(nil), already...)
		}
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, isString := item.(string); isString {
			out = append(out, s)
		}
	}
	return out
}

// EvidenceMeta configures grounding retry eligibility and citation-panel labels.
type EvidenceMeta struct {
	UILabel        string `yaml:"ui_label,omitempty"`
	UICheckID      string `yaml:"ui_check_id,omitempty"`
	InSessionRetry bool   `yaml:"in_session_retry,omitempty"`
}

// ScenarioEntry is a parametrized contract-test shape sample.
type ScenarioEntry struct {
	ID             string         `yaml:"id"`
	Tool           string         `yaml:"tool,omitempty"`
	Vars           map[string]any `yaml:"vars,omitempty"`
	ExpectContains []string       `yaml:"expect_contains,omitempty"`
	Request        map[string]any `yaml:"request,omitempty"`
}

// RejectBlock is a parsed reject block.
type RejectBlock struct {
	Code string
	What string
	// Cause is the occurrence detail required for blocking guidance.
	Cause string
	Fix   string
}
