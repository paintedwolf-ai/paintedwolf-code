package rules

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/guidance"
)

// RulesConfig is the on-disk rules YAML shape.
type RulesConfig struct {
	Rules []RuleEntry `yaml:"rules"`
}

// RuleEntry is one posture rule: a when condition map and its then outcome.
type RuleEntry struct {
	ID   string         `yaml:"id"`
	When map[string]any `yaml:"when"`
	Then RuleAction     `yaml:"then"`
}

// RuleAction is the declared action of a matched posture rule.
type RuleAction struct {
	Deny RuleDenial `yaml:"deny"`
}

// RuleDenial contains the guidance for a denied action. MinRequired is the
// required action when it differs from the message. Both are plan copy
// (conditions.RenderPlanCopy).
type RuleDenial struct {
	Code          string `yaml:"code"`
	Message       string `yaml:"message"`
	PlanMilestone string `yaml:"plan_milestone,omitempty"`
	MinRequired   string `yaml:"min_required,omitempty"`
	MaxPlaybook   string `yaml:"max_playbook,omitempty"`
}

func (d RuleDenial) phase() (string, string, error) {
	if d.PlanMilestone == "" {
		return "", "", nil
	}
	milestones, err := guidance.PlanMilestonesFor("plan")
	if err != nil {
		return "", "", err
	}
	for i, m := range milestones {
		if m.ID == d.PlanMilestone {
			return strconv.Itoa(i), m.Label, nil
		}
	}
	return "", "", fmt.Errorf("unknown plan milestone %q", d.PlanMilestone)
}

func (d RuleDenial) validate() error {
	if strings.TrimSpace(d.Code) == "" || strings.TrimSpace(d.Message) == "" {
		return fmt.Errorf("then.deny requires code and message")
	}
	if _, _, err := d.phase(); err != nil {
		return err
	}
	for _, text := range []string{d.Message, d.MinRequired} {
		if err := conditions.ValidatePlanCopy(text); err != nil {
			return err
		}
	}
	return nil
}

// LoadRulesConfig reads one shipped posture-rules file.
func LoadRulesConfig(rel config.Rel) (*RulesConfig, error) {
	data, err := config.Read(rel)
	if err != nil {
		return nil, err
	}
	return DecodeRulesConfig(data)
}

// DecodeRulesConfig validates each posture rule and its denial's text.
func DecodeRulesConfig(data []byte) (*RulesConfig, error) {
	var cfg RulesConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return nil, err
	}
	for i := range cfg.Rules {
		rule := &cfg.Rules[i]
		if _, err := CanonicalWhenLeaves(rule.When); err != nil {
			return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
		}
		if err := rule.Then.Deny.validate(); err != nil {
			return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
		}
	}
	return &cfg, nil
}

// LoadBundledRules loads every shipped posture-rules file, keyed by base name.
func LoadBundledRules() (map[string]*RulesConfig, error) {
	entries, err := config.List(config.PostureRulesDir)
	if err != nil {
		return nil, err
	}
	packs := make(map[string]*RulesConfig)
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		cfg, err := LoadRulesConfig(config.PostureRulesDir.Join(e.Name()))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		key := NormalizeRulesPath(config.PostureRulesDir.Join(e.Name()).String())
		packs[key] = cfg
	}
	if len(packs) == 0 {
		return nil, fmt.Errorf("no rule files in %s", config.PostureRulesDir)
	}
	if err := ValidateRulesIndex(packs); err != nil {
		return nil, err
	}
	return packs, nil
}

// LoadBundledRuleConfigs loads every shipped posture-rules file.
func LoadBundledRuleConfigs() ([]*RulesConfig, error) {
	packs, err := LoadBundledRules()
	if err != nil {
		return nil, err
	}
	configs := make([]*RulesConfig, 0, len(packs))
	for _, cfg := range packs {
		configs = append(configs, cfg)
	}
	return configs, nil
}
