package rules

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"gopkg.in/yaml.v3"
)

// ProjectRules is the on-disk project rule document.
type ProjectRules struct {
	Rules []RuleDefinition `yaml:"rules"`
}

// RuleDefinition is one machine-evaluated rule of a project. Where it holds,
// the call is refused.
type RuleDefinition struct {
	When          string `yaml:"when"`
	Code          string `yaml:"code"`
	Message       string `yaml:"message,omitempty"`
	// PhaseRequired is accepted so that files with it load. It has no effect.
	PhaseRequired string `yaml:"phase_required,omitempty"`
	// File is the absolute path of the file that holds the rule.
	File string `yaml:"-"`
}

// ProjectRulesDir is <overlay>/rules under a project root.
func ProjectRulesDir(projectDir string) string {
	return filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
}

// cachedProjectRules binds a merge to its source fingerprint.
type cachedProjectRules struct {
	fingerprint string
	rules       ProjectRules
}

// ProjectRulesOverlay revalidates cached rules by content on every read.
type ProjectRulesOverlay struct {
	mu       sync.RWMutex
	registry *conditions.ConditionRegistry
	codes    registered.SessionCodes
	cache    map[string]cachedProjectRules
}

// NewProjectRulesOverlay creates a project rule evaluator. codes resolves a
// rule's code against the catalog in effect for the evaluated session.
func NewProjectRulesOverlay(registry *conditions.ConditionRegistry, codes registered.SessionCodes) *ProjectRulesOverlay {
	return &ProjectRulesOverlay{
		registry: registry,
		codes:    codes,
		cache:    make(map[string]cachedProjectRules),
	}
}

// rulesFingerprint identifies the exact files that produced a cached merge.
func rulesFingerprint(rootPaths []string) (string, error) {
	var b strings.Builder
	for _, rootPath := range rootPaths {
		rootPath = strings.TrimSpace(rootPath)
		if rootPath == "" {
			continue
		}
		dir := ProjectRulesDir(rootPath)
		b.WriteString(filepath.Clean(rootPath))
		b.WriteByte('\x00')
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				b.WriteString("absent\x00")
				continue
			}
			return "", fmt.Errorf("read project rules directory %s: %w", dir, err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
				continue
			}
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			path := filepath.Join(dir, name)
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return "", fmt.Errorf("read project rules file %s: %w", path, readErr)
			}
			sum := sha256.Sum256(data)
			fmt.Fprintf(&b, "%s:%x\x00", name, sum)
		}
	}
	return b.String(), nil
}

func currentRulesFingerprint(rootPaths []string) (string, error) {
	if err := settingsoverlay.CheckFormats(rootPaths); err != nil {
		return "", err
	}
	return rulesFingerprint(rootPaths)
}

func (o *ProjectRulesOverlay) loadStable(rootPaths []string) (ProjectRules, string, error) {
	const attempts = 3
	for range attempts {
		before, err := currentRulesFingerprint(rootPaths)
		if err != nil {
			return ProjectRules{}, "", err
		}
		rules, err := o.loadProjectRulesFromOverlayRoots(rootPaths)
		if err != nil {
			return ProjectRules{}, "", err
		}
		after, err := currentRulesFingerprint(rootPaths)
		if err != nil {
			return ProjectRules{}, "", err
		}
		if before == after {
			return rules, after, nil
		}
	}
	return ProjectRules{}, "", fmt.Errorf("project rules changed while loading")
}

// WarmOverlays validates and caches rules from ordered overlay roots.
func (o *ProjectRulesOverlay) WarmOverlays(rootPaths []string) error {
	if o == nil {
		return nil
	}
	key := project.OverlayCacheKey(rootPaths)
	if key == "" {
		return nil
	}
	rules, fingerprint, err := o.loadStable(rootPaths)
	if err != nil {
		return err
	}
	o.mu.Lock()
	o.cache[key] = cachedProjectRules{fingerprint: fingerprint, rules: rules}
	o.mu.Unlock()
	return nil
}

// GetOverlays returns merged project rules for ordered overlay roots.
func (o *ProjectRulesOverlay) GetOverlays(rootPaths []string) (ProjectRules, error) {
	if o == nil {
		return ProjectRules{}, nil
	}
	key := project.OverlayCacheKey(rootPaths)
	if key == "" {
		return ProjectRules{}, nil
	}
	fingerprint, err := currentRulesFingerprint(rootPaths)
	if err != nil {
		return ProjectRules{}, err
	}
	o.mu.RLock()
	cached, ok := o.cache[key]
	o.mu.RUnlock()
	if ok && cached.fingerprint == fingerprint {
		return cloneProjectRules(cached.rules), nil
	}

	rules, fingerprint, err := o.loadStable(rootPaths)
	if err != nil {
		return ProjectRules{}, err
	}
	o.mu.Lock()
	o.cache[key] = cachedProjectRules{fingerprint: fingerprint, rules: rules}
	o.mu.Unlock()
	return cloneProjectRules(rules), nil
}

// Evaluate applies project overlay rules after bundled posture/manifest evaluation.
// Project deny rules override bundled allow outcomes.
func (o *ProjectRulesOverlay) Evaluate(ctx context.Context, reg *conditions.ConditionRegistry, eval EvalContext) (*RuleOutcome, error) {
	if o == nil {
		return &RuleOutcome{Allowed: true}, nil
	}
	rootPaths := eval.OverlayRootPaths
	if len(rootPaths) == 0 && strings.TrimSpace(eval.ProjectDir) != "" {
		rootPaths = []string{eval.ProjectDir}
	}
	if len(rootPaths) == 0 {
		return &RuleOutcome{Allowed: true}, nil
	}
	rules, err := o.GetOverlays(rootPaths)
	if err != nil {
		return nil, err
	}
	if reg == nil {
		reg = o.registry
	}
	var unread *RuleOutcome
	for _, def := range rules.Rules {
		ok, err := MatchWhenExpr(reg, def.When, eval)
		if err != nil {
			if unread == nil {
				slog.WarnContext(ctx, "condition of a project rule could not be read", "file", def.File, "when", def.When, "error", err)
				unread = def.refusal(policycode.ApprovalRuleDenied)
				unread.Project.Unread = true
			}
			continue
		}
		if !ok {
			continue
		}
		// A code the session's catalog does not declare is raised as an
		// approval rule deny, which names the code.
		code, ok := o.codes.PolicyCode(ctx, eval.SessionID, def.Code)
		if !ok {
			code = policycode.ApprovalRuleDenied
		}
		return def.refusal(code), nil
	}
	if unread != nil {
		return unread, nil
	}
	return &RuleOutcome{Allowed: true}, nil
}

func (r RuleDefinition) refusal(code policycode.Code) *RuleOutcome {
	out := refusal(code, cmp.Or(r.Message, r.Code), "")
	out.Project = &ProjectRule{Code: r.Code, Message: r.Message, File: r.File}
	return out
}

func (o *ProjectRulesOverlay) loadProjectRulesFromOverlayRoots(rootPaths []string) (ProjectRules, error) {
	var merged []RuleDefinition
	for _, rootPath := range rootPaths {
		rootPath = strings.TrimSpace(rootPath)
		if rootPath == "" {
			continue
		}
		cfg, err := o.loadProjectRulesFromDir(rootPath)
		if err != nil {
			return ProjectRules{}, err
		}
		merged = mergeProjectRuleDefinitions(merged, cfg.Rules)
	}
	return ProjectRules{Rules: merged}, nil
}

func (o *ProjectRulesOverlay) loadProjectRulesFromDir(projectDir string) (ProjectRules, error) {
	dir := ProjectRulesDir(projectDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ProjectRules{}, nil
		}
		return ProjectRules{}, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		files = append(files, e.Name())
	}
	sort.Strings(files)

	var merged []RuleDefinition
	for _, name := range files {
		path := filepath.Join(dir, name)
		cfg, err := loadProjectRulesFile(path)
		if err != nil {
			return ProjectRules{}, fmt.Errorf("%s: %w", path, err)
		}
		for i, rule := range cfg.Rules {
			if err := validateProjectRule(o.registry, rule); err != nil {
				return ProjectRules{}, fmt.Errorf("%s rule %d (%s): %w", path, i+1, rule.Code, err)
			}
			cfg.Rules[i].File = path
		}
		merged = mergeProjectRuleDefinitions(merged, cfg.Rules)
	}
	return ProjectRules{Rules: merged}, nil
}

func loadProjectRulesFile(path string) (ProjectRules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ProjectRules{}, err
	}
	var cfg ProjectRules
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return ProjectRules{}, fmt.Errorf("parse project rules: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return ProjectRules{}, fmt.Errorf("parse project rules: multiple YAML documents are not allowed")
		}
		return ProjectRules{}, fmt.Errorf("parse project rules: %w", err)
	}
	return normalizeProjectRules(cfg), nil
}

func normalizeProjectRules(cfg ProjectRules) ProjectRules {
	out := make([]RuleDefinition, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		r.When = strings.TrimSpace(r.When)
		r.Code = strings.TrimSpace(r.Code)
		r.Message = strings.TrimSpace(r.Message)
		out = append(out, r)
	}
	return ProjectRules{Rules: out}
}

func projectRuleKey(r RuleDefinition) string {
	return r.When + "\x00" + r.Code
}

func mergeProjectRuleDefinitions(base, overlay []RuleDefinition) []RuleDefinition {
	byKey := make(map[string]RuleDefinition, len(base)+len(overlay))
	order := make([]string, 0, len(base)+len(overlay))
	for _, r := range base {
		k := projectRuleKey(r)
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = r
	}
	for _, r := range overlay {
		k := projectRuleKey(r)
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = r
	}
	out := make([]RuleDefinition, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out
}

func validateProjectRule(reg *conditions.ConditionRegistry, def RuleDefinition) error {
	if def.Code == "" {
		return fmt.Errorf("code is required")
	}
	return ValidateWhenExpr(reg, def.When)
}

func cloneProjectRules(in ProjectRules) ProjectRules {
	out := make([]RuleDefinition, len(in.Rules))
	copy(out, in.Rules)
	return ProjectRules{Rules: out}
}
