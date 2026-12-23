package rules

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// PostureRulesSource resolves bundled rule file paths for a session posture.
type PostureRulesSource interface {
	RulesPaths(posture api.SessionPosture) ([]string, error)
}

// PostureRuleEngine evaluates only the rule files bound to Session.posture.
type PostureRuleEngine struct {
	Postures    PostureRulesSource
	RulesByPath map[string]*RulesConfig
	Registry    *conditions.ConditionRegistry
	Overlay     *ProjectRulesOverlay
	// ProjectSettingsApply controls project rules. Nil is closed.
	ProjectSettingsApply func(ctx context.Context, projectID string) bool
}

// NewPostureRuleEngine wires posture-scoped rule evaluation for Prompt tool gating.
func NewPostureRuleEngine(postures PostureRulesSource, rulesByPath map[string]*RulesConfig, registry *conditions.ConditionRegistry) (*PostureRuleEngine, error) {
	if postures == nil {
		return nil, fmt.Errorf("posture rules source required")
	}
	if len(rulesByPath) == 0 {
		return nil, fmt.Errorf("bundled rules required")
	}
	if registry == nil {
		return nil, fmt.Errorf("condition registry required")
	}
	if err := validateBundledRules(registry, rulesByPath); err != nil {
		return nil, err
	}
	return &PostureRuleEngine{
		Postures:    postures,
		RulesByPath: rulesByPath,
		Registry:    registry,
	}, nil
}

// validateBundledRules rejects a rule whose when clause cannot resolve, so a
// resolution failure during evaluation is fatal, and a rule that raises a code
// the policy registry holds no row for.
func validateBundledRules(registry *conditions.ConditionRegistry, rulesByPath map[string]*RulesConfig) error {
	paths := make([]string, 0, len(rulesByPath))
	for path := range rulesByPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var codes []string
	for _, path := range paths {
		cfg := rulesByPath[path]
		if cfg == nil {
			continue
		}
		for i, rule := range cfg.Rules {
			if err := ValidateWhen(registry, rule.When); err != nil {
				return fmt.Errorf("%s rule %d: %w", path, i, err)
			}
			if id := denyCode(rule); id != "" {
				codes = append(codes, id)
			}
		}
	}
	return hintregistry.RequireRows(codes)
}

// Evaluate runs ordered rules from posture-bound packs, manifest rule paths, then project overlay.
//
// Rule file precedence:
//  1. PostureRules from effective posture registry (EvalContext, includes project overlay)
//  2. ManifestRules from active workflow manifest (EvalContext, appended, deduped)
//  3. Project <overlay>/rules/* overlay (deny overrides bundled allow)
func (e *PostureRuleEngine) Evaluate(ctx context.Context, eval EvalContext) (*RuleOutcome, error) {
	if e == nil {
		return &RuleOutcome{Allowed: true}, nil
	}
	if eval.Ctx == nil {
		eval.Ctx = ctx
	}
	if eval.SessionPosture == "" {
		return &RuleOutcome{
			Allowed: false,
			Code:    policycode.SpecPostureUnresolved,
			Message: "session posture required before tool execution",
		}, nil
	}
	paths := append([]string(nil), eval.PostureRules...)
	if len(paths) == 0 {
		var err error
		paths, err = e.Postures.RulesPaths(eval.SessionPosture)
		if err != nil {
			return &RuleOutcome{ //nolint:nilerr // err.Error() carried as RuleOutcome.Message
				Allowed: false,
				Code:    policycode.PostureUnknown,
				Message: err.Error(),
			}, nil
		}
	}
	paths = MergeRulesPaths(paths, eval.ManifestRules)
	rules, err := e.rulesForPaths(paths)
	if err != nil {
		return nil, err
	}
	outcome, err := evaluateOrderedRules(e.Registry, rules, eval)
	if err != nil {
		return nil, err
	}
	if outcome != nil && !outcome.Allowed {
		return outcome, nil
	}
	overlayOutcome, err := e.EvaluateProjectOverlay(ctx, eval)
	if err != nil {
		return nil, err
	}
	if overlayOutcome != nil && !overlayOutcome.Allowed {
		return overlayOutcome, nil
	}
	return outcome, nil
}

// EvaluateProjectOverlay applies only project overlay rules when project settings apply.
func (e *PostureRuleEngine) EvaluateProjectOverlay(ctx context.Context, eval EvalContext) (*RuleOutcome, error) {
	if e == nil || e.Overlay == nil || !e.projectSettingsApply(ctx, eval) {
		return &RuleOutcome{Allowed: true}, nil
	}
	if len(eval.OverlayRootPaths) == 0 && strings.TrimSpace(eval.ProjectDir) == "" {
		return &RuleOutcome{Allowed: true}, nil
	}
	if eval.Ctx == nil {
		eval.Ctx = ctx
	}
	return e.Overlay.Evaluate(e.Registry, eval)
}

// LaunchWriteRules answers for a program the host starts for a project outside
// any session. Conditions that read a session see none.
func (e *PostureRuleEngine) LaunchWriteRules(ctx context.Context, projectID string, roots []string) confine.WriteRules {
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return confine.WriteRules{Folders: err.Error()}
	}
	eval := NewEvalContext(nil, "", nil, "", "", "")
	eval.ProjectID, eval.OverlayRootPaths = projectID, roots
	eval.ReachedEffect = &toolcontract.ReachedEffect{Effects: mutation}
	return LaunchWriteRulesOf(e.EvaluateProjectOverlay(ctx, eval))
}

// LaunchWriteRulesOf turns the rules' answer about one write into what a
// started program may not change. Rules nobody can read refuse the write.
func LaunchWriteRulesOf(outcome *RuleOutcome, err error) confine.WriteRules {
	switch {
	case err != nil:
		return confine.WriteRules{Folders: err.Error()}
	case outcome != nil && !outcome.Allowed:
		return confine.WriteRules{Folders: cmp.Or(outcome.Message, outcome.Code.String())}
	default:
		return confine.WriteRules{}
	}
}

func (e *PostureRuleEngine) rulesForPaths(paths []string) ([]RuleEntry, error) {
	var out []RuleEntry
	for _, raw := range paths {
		key := NormalizeRulesPath(raw)
		cfg, ok := e.RulesByPath[key]
		if !ok {
			return nil, fmt.Errorf("missing rule file %q for posture", key)
		}
		out = append(out, cfg.Rules...)
	}
	return out, nil
}

func (e *PostureRuleEngine) projectSettingsApply(ctx context.Context, eval EvalContext) bool {
	if e == nil || e.ProjectSettingsApply == nil {
		return false
	}
	projectID := strings.TrimSpace(eval.ProjectID)
	if projectID == "" {
		return false
	}
	return e.ProjectSettingsApply(ctx, projectID)
}

// NormalizeRulesPath canonicalizes a declared rule path to its config-relative
// form, the loaded index key. A leading "config/" maps to the same key.
func NormalizeRulesPath(path string) string {
	path = filepath.ToSlash(strings.TrimSpace(path))
	return strings.TrimPrefix(path, "config/")
}

// MergeRulesPaths appends manifest rule paths after posture paths with stable dedupe.
func MergeRulesPaths(posturePaths, manifestPaths []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, list := range [][]string{posturePaths, manifestPaths} {
		for _, raw := range list {
			key := NormalizeRulesPath(raw)
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	return out
}

// ValidatePostureRules ensures every posture rules path exists in the loaded rule index.
func ValidatePostureRules(postures PostureRulesSource, allPostures []api.SessionPosture, rulesByPath map[string]*RulesConfig) error {
	if postures == nil {
		return fmt.Errorf("posture rules source required")
	}
	for _, posture := range allPostures {
		paths, err := postures.RulesPaths(posture)
		if err != nil {
			return fmt.Errorf("posture %q: %w", posture, err)
		}
		if len(paths) == 0 {
			return fmt.Errorf("posture %q: no rules paths", posture)
		}
		for _, p := range paths {
			key := NormalizeRulesPath(p)
			if _, ok := rulesByPath[key]; !ok {
				return fmt.Errorf("posture %q: rule file %q not loaded", posture, key)
			}
		}
	}
	return ValidateRulesIndex(rulesByPath)
}

// ValidateRulesIndex rejects duplicate rule ids across bundled rule files.
func ValidateRulesIndex(rulesByPath map[string]*RulesConfig) error {
	seen := map[string]string{}
	for path, cfg := range rulesByPath {
		if cfg == nil {
			return fmt.Errorf("nil rules config at %q", path)
		}
		for _, rule := range cfg.Rules {
			if prev, ok := seen[rule.ID]; ok {
				return fmt.Errorf("duplicate rule id %q in %s and %s", rule.ID, prev, path)
			}
			seen[rule.ID] = path
		}
	}
	return nil
}
