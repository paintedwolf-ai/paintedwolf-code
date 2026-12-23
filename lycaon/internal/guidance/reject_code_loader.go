package guidance

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// RejectCodeView holds rendering metadata; Instead supplies branch_instruction.
type RejectCodeView struct {
	ID   string
	Emit string
	// Effect and Anchor distinguish blocked calls from post-call warnings.
	Effect    string
	Anchor    string
	Category  string
	Severity  string
	Tools     []string
	What      string
	Cause     string
	Why       string
	Fix       string
	Instead   string
	Scenarios []ScenarioEntry
}

// LoadHintConfig reads and merges all hint code YAML files under dir, which may
// be bundled policy or a host overlay.
func LoadHintConfig(dir extpacks.Source) (*HintConfig, error) {
	entries, err := hintregistry.List(dir)
	if err != nil {
		return nil, err
	}
	return hintConfigFromEntries(entries)
}

// LoadHintConfigStock unions policy/ across every contributing pack.
func LoadHintConfigStock() (*HintConfig, error) {
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	key := hintregistry.EffectivePolicyKey(catalog)
	if cfg, ok := effectiveHintCache.lookup(key); ok {
		return cfg, nil
	}
	entries, err := hintregistry.ListEffectiveWithCatalog(catalog)
	if err != nil {
		return nil, err
	}
	cfg, err := hintConfigFromEntries(entries)
	if err != nil {
		return nil, err
	}
	effectiveHintCache.store(key, cfg)
	return cfg, nil
}

// HintCodeUILabel returns the ui_label configured for a hint code in its evidence meta, falling back to the code.
func HintCodeUILabel(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	cfg, err := LoadHintConfigStock()
	if err != nil || cfg == nil {
		return code
	}
	ent, ok := cfg.HintCodes[code]
	if !ok {
		return code
	}
	if ent.Evidence != nil && strings.TrimSpace(ent.Evidence.UILabel) != "" {
		return strings.TrimSpace(ent.Evidence.UILabel)
	}
	return code
}

// hintConfigCacheCap matches the policy registry's retained sets.
const hintConfigCacheCap = 4

var effectiveHintCache = hintConfigCache{configs: map[string]*HintConfig{}}

type hintConfigCache struct {
	mu      sync.Mutex
	configs map[string]*HintConfig
	order   []string
}

func (c *hintConfigCache) lookup(key string) (*HintConfig, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, ok := c.configs[key]
	if !ok {
		return nil, false
	}
	return cfg.Clone(), true
}

func (c *hintConfigCache) store(key string, cfg *HintConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.configs[key]; exists {
		return
	}
	if len(c.order) == hintConfigCacheCap {
		delete(c.configs, c.order[0])
		c.order = c.order[1:]
	}
	c.configs[key] = cfg.Clone()
	c.order = append(c.order, key)
}

func hintConfigFromEntries(entries []hintregistry.Entry) (*HintConfig, error) {
	merged := &HintConfig{HintCodes: map[string]HintEntry{}}
	for _, ent := range entries {
		var row HintEntry
		if err := config.DecodeYAML(ent.Body, &row); err != nil {
			return nil, fmt.Errorf("%s: %w", ent.Path, err)
		}
		for _, sc := range row.Scenarios {
			if err := oarcopy.CheckScenarioVars(sc.Vars); err != nil {
				return nil, fmt.Errorf("%s: scenario %q: %w", ent.Path, sc.ID, err)
			}
		}
		row.UIVisibility = ent.Properties.UIVisibility
		merged.HintCodes[ent.Code] = row
	}
	return merged, nil
}

// Copy-only emit channels. A banner rides on a tool result, a ui: target is
// drawn by Den, and an inject: target renders inside the prompt block of the
// inform anchor it names (inject:active_workflow is inject.active_workflow).
const (
	EmitBanner       = "banner"
	EmitUIPrefix     = "ui:"
	EmitInjectPrefix = "inject:"
)

// NormalizeRejectCodeView preserves omitted explanations and remedies.
func NormalizeRejectCodeView(code string, entry HintEntry) RejectCodeView {
	view := RejectCodeView{
		ID:        strings.TrimSpace(code),
		Emit:      strings.TrimSpace(entry.Emit),
		Effect:    strings.TrimSpace(entry.Effect),
		Anchor:    strings.TrimSpace(entry.Anchor),
		Category:  strings.TrimSpace(entry.Category),
		Severity:  strings.TrimSpace(entry.Severity),
		Tools:     append([]string(nil), entry.Tools...),
		What:      strings.TrimSpace(entry.What),
		Cause:     strings.TrimSpace(entry.Cause),
		Why:       strings.TrimSpace(entry.Why),
		Fix:       strings.TrimSpace(entry.Fix),
		Instead:   strings.TrimSpace(entry.Instead),
		Scenarios: scenarioRows(entry),
	}
	msg := strings.TrimSpace(entry.Message)
	if view.What == "" {
		view.What = msg
	}
	if view.What == "" {
		view.What = view.ID
	}
	return view
}

func scenarioRows(entry HintEntry) []ScenarioEntry {
	return append([]ScenarioEntry(nil), entry.Scenarios...)
}

// ScenarioVars builds scenario variables with the selected tool.
func ScenarioVars(entry HintEntry, sc ScenarioEntry) map[string]any {
	out := map[string]any{}
	for k, v := range sc.Vars {
		if value, ok := oarcopy.ExecutableFixture(k, v); ok {
			v = value
		}
		out[k] = v
	}
	if _, ok := out["tool"]; !ok {
		if tool := scenarioTool(entry, sc); tool != "" {
			out["tool"] = tool
		}
	}
	return out
}

// scenarioTool picks the tool a scenario rehearses: the one it names, else the
// first tool its card selects. A card with no selector rehearses without a
// tool, which renders the same way production does for its non-tool callers.
func scenarioTool(entry HintEntry, sc ScenarioEntry) string {
	if tool := strings.TrimSpace(sc.Tool); tool != "" {
		return tool
	}
	for _, tool := range append(append([]string(nil), entry.Tools...), entry.Operations()...) {
		if tool = strings.TrimSpace(tool); tool != "" {
			return tool
		}
	}
	return ""
}

// RenderUnifiedRejectBlock renders the single reject template for a code.
func RenderUnifiedRejectBlock(ctx context.Context, code string, entry HintEntry, data map[string]any) (string, error) {
	view := NormalizeRejectCodeView(code, entry)
	var what, cause, why, fix, instead any
	if pongoplain.ObservingOutput(ctx) {
		facts := oarcopy.FactsFromData(data)
		renderTracked := func(tmpl string) any {
			trimmed, lead, bindings := renderFieldTemplateWithBindings(tmpl, facts)
			return composedAuthoredField(trimmed, lead, resolveEmittedDataValues(bindings, data), bindingDynamicSpans(bindings))
		}
		what = renderTracked(view.What)
		cause = renderTracked(view.Cause)
		why = renderTracked(view.Why)
		fix = renderTracked(view.Fix)
		instead = renderTracked(view.Instead)
	} else {
		what = renderFieldTemplate(view.What, data)
		cause = renderFieldTemplate(view.Cause, data)
		why = renderFieldTemplate(view.Why, data)
		fix = renderFieldTemplate(view.Fix, data)
		instead = renderFieldTemplate(view.Instead, data)
	}
	payload := map[string]any{
		"execution": commandRecoveryView(data),
		"code":      view.ID,
		"emit":      view.Emit,
		"effect":    view.Effect,
		"anchor":    view.Anchor,
		"category":  view.Category,
		"what":      what,
		"cause":     cause,
		"why":       why,
		"fix":       fix,
		"instead":   instead,
	}
	return RenderGuidance(ctx, "reject/_reject", payload)
}

func renderFieldTemplate(tmpl string, ctx map[string]any) string {
	tmpl = strings.TrimSpace(tmpl)
	if tmpl == "" {
		return tmpl
	}
	return strings.TrimSpace(oarcore.RenderCopy(tmpl, oarcopy.FactsFromData(ctx)))
}

// ReviewIdentityFields returns the detail fields the effective policy declares
// as the review identity of code; an undeclared code has none.
func ReviewIdentityFields(code string) []string {
	cfg, err := LoadHintConfigStock()
	if err != nil || cfg == nil {
		return nil
	}
	return cfg.HintCodes[strings.TrimSpace(code)].ReviewIdentity
}

func renderFieldTemplateWithBindings(tmpl string, facts map[string]any) (string, int, []oarcore.EmittedBinding) {
	tmpl = strings.TrimSpace(tmpl)
	if tmpl == "" {
		return tmpl, 0, nil
	}
	rendered, bindings := oarcore.RenderCopyWithBindings(tmpl, facts)
	trimmed, lead := trimSpaceOffset(rendered)
	return trimmed, lead, bindings
}
