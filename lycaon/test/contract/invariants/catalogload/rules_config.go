package catalogload

import (
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/rules"
	sessionposture "github.com/lycaon/lycaon/internal/session/posture"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// postureRules returns every bundled posture rule file, loaded.
func postureRules(r *invariants.Run) map[string]*rules.RulesConfig {
	out := map[string]*rules.RulesConfig{}
	for _, rel := range r.Glob("lycaon/config/packs/painted-wolf/platform/host/posture-rules/*.yaml") {
		name := rel[strings.LastIndex(rel, "/")+1:]
		cfg, err := rules.LoadRulesConfig(config.PostureRulesDir.Join(name))
		r.Must(err)
		out[name] = cfg
	}
	return out
}

// ruleConditions returns the condition registry with the rule conditions.
func ruleConditions(r *invariants.Run) *conditions.ConditionRegistry {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	r.Must(err)
	r.Must(rules.RegisterRuleConditions(reg))
	return reg
}

// knownWhenKey reports a when key the rules engine fixes or a condition implements.
func knownWhenKey(reg *conditions.ConditionRegistry, key string) bool {
	return key == "posture_is" || (!vocabulary.IsHostOnlyCondition(key) && reg.Has(key))
}

// legacyPostures are retired posture values.
var legacyPostures = []string{"plan", "implement", "delegation", "security"}

var rulesConfig = []invariants.Invariant{{
	// Every bundled rule declares a denial. Incomplete or unknown actions
	// must be rejected before a matching rule can decide a tool invocation.
	Name:    "posture-rules-require-declared-denials",
	Claim:   "Every bundled rule declares a denial. Incomplete or unknown actions must be rejected before a matching rule can decide a tool invocation.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "DecodeRulesConfig")},
	Check: func(r *invariants.Run) {
		for name, cfg := range postureRules(r) {
			for _, rule := range cfg.Rules {
				deny := rule.Then.Deny
				for _, action := range []any{
					nil, false, "deny", []string{"deny"}, map[string]any{},
					map[string]any{"undeclared": deny},
					map[string]any{"deny": nil},
					map[string]any{"deny": true},
					map[string]any{"deny": map[string]string{"code": deny.Code}},
					map[string]any{"deny": map[string]string{"message": deny.Message}},
					map[string]any{"deny": deny, "undeclared": true},
				} {
					entry := map[string]any{"id": rule.ID, "when": rule.When, "then": action}
					data, err := yaml.Marshal(map[string]any{"rules": []any{entry}})
					r.Must(err)
					if _, err := rules.DecodeRulesConfig(data); err == nil {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s loaded invalid action %#v", name, rule.ID, action)
					}
				}
			}
		}
	},
}, {
	// A posture rule's when keys are implemented and its posture is valid.
	Name:    "rule-yaml-when-keys-are-implemented",
	Claim:   "A posture rule's when keys are implemented and its posture is valid.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "RegisterRuleConditions")},
	Check: func(r *invariants.Run) {
		reg := ruleConditions(r)
		for name, cfg := range postureRules(r) {
			for _, rule := range cfg.Rules {
				if err := rules.ValidateWhen(reg, rule.When); err != nil {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: %v", name, rule.ID, err)
				}
				for key, raw := range rule.When {
					if !knownWhenKey(reg, key) {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: unknown when key %s", name, rule.ID, key)
					}
					if val, _ := raw.(string); key == "posture_is" && !sessionposture.ValidSessionPosture(val) {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: invalid posture_is %q", name, rule.ID, val)
					}
				}
			}
		}
	},
}, {
	// A rule's canonical when string parses, stays in the whitelist and
	// names only known keys.
	Name:    "rule-canonical-when-matches-the-when-keys",
	Claim:   "A rule's canonical when string parses, stays in the whitelist and names only known keys.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "CanonicalWhenLeaves"), invariants.Func("internal/boolexpr", "ValidateWhitelist")},
	Check: func(r *invariants.Run) {
		reg := ruleConditions(r)
		for name, cfg := range postureRules(r) {
			for _, rule := range cfg.Rules {
				leaves, err := rules.CanonicalWhenLeaves(rule.When)
				if err != nil {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: %v", name, rule.ID, err)
					continue
				}
				rendered := make([]string, 0, len(leaves))
				for _, leaf := range leaves {
					if leaf.Negated {
						rendered = append(rendered, "not "+leaf.Name)
					} else {
						rendered = append(rendered, leaf.Name)
					}
				}
				canon := strings.Join(rendered, " and ")
				tree, err := boolexpr.Parse(canon)
				if err != nil {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: parse %q: %v", name, rule.ID, canon, err)
					continue
				}
				if err := boolexpr.ValidateWhitelist(tree); err != nil {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: whitelist: %v", name, rule.ID, err)
				}
				for _, id := range boolexpr.CollectIdents(tree) {
					if !strings.HasPrefix(id, "posture_is_") && !knownWhenKey(reg, id) {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s rule %s: canonical %q names the unknown key %s", name, rule.ID, canon, id)
					}
				}
			}
		}
	},
}, {
	// Workflows reference only implemented plan predicates.
	Name:    "bundled-workflows-reference-implemented-predicates",
	Claim:   "Workflows reference only implemented plan predicates.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/validation", "ValidateBundled")},
	Check: func(r *invariants.Run) {
		manifests, err := workflowdef.RegistryFromDirs("")
		r.Must(err)
		ruleConfigs, err := rules.LoadBundledRuleConfigs()
		r.Must(err)
		for _, diag := range workflowvalidation.ValidateBundled(ruleConditions(r), manifests, ruleConfigs) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%v", diag)
		}
	},
}, {
	// A workflow agent declares its tools policy.
	Name:    "workflow-agents-declare-a-tools-policy",
	Claim:   "A workflow agent declares its tools policy.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf")},
	Check: func(r *invariants.Run) {
		seen := 0
		for _, f := range r.Tree("lycaon/config/packs/painted-wolf", ".yaml") {
			if !strings.HasSuffix(f.Rel, "/workflow.yaml") {
				continue
			}
			seen++
			var doc struct {
				Agents []struct {
					ID    string `yaml:"id"`
					Tools string `yaml:"tools"`
				} `yaml:"agents"`
			}
			r.Must(yaml.Unmarshal(f.Bytes(), &doc))
			for _, agent := range doc.Agents {
				if strings.TrimSpace(agent.Tools) == "" {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: agent %s declares no tools policy", f.Rel, agent.ID)
				}
			}
		}
		r.Expect(seen, "workflow manifests")
	},
}, {
	// Manifest postures are current session postures, never phase ids.
	Name:    "bundled-manifest-postures-are-valid",
	Claim:   "Manifest postures are current session postures, never phase ids.",
	Anchors: []invariants.Anchor{invariants.Func("internal/session/posture", "ValidSessionPosture")},
	Check: func(r *invariants.Run) {
		reg, err := workflowdef.RegistryFromDirs("")
		r.Must(err)
		check := func(key, field, value string, m workflowdef.Manifest) {
			if !sessionposture.ValidSessionPosture(value) || contains(legacyPostures, value) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s %s = %q is not a current session posture", key, field, value)
			}
			if contains(m.Phases, value) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s %s = %q conflates a posture with a phase id", key, field, value)
			}
		}
		for key, m := range reg.All() {
			if ip := strings.TrimSpace(m.InitialPosture); ip != "" {
				check(key, "initial_posture", ip, m)
				if got := m.Summary().InitialPosture; got != ip {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: summary initial_posture %q differs from the manifest's %q", key, got, ip)
				}
			}
			for _, def := range m.PhaseDefs {
				if sp := strings.TrimSpace(def.OnEnter.SetPosture); sp != "" {
					check(key, "on_enter.set_posture on "+def.ID, sp, m)
				}
			}
		}
	},
}, {
	// Every gate leaf a bundled manifest uses is a registered condition, and
	// every complete_when and gate is in the workflow vocabulary.
	Name:    "bundled-manifest-vocabulary-is-registered",
	Claim:   "Every gate leaf a bundled manifest uses is a registered condition, and every complete_when and gate is in the workflow vocabulary.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "CollectManifestVocabulary")},
	Check: func(r *invariants.Run) {
		reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
		r.Must(err)
		manifests, err := workflowdef.RegistryFromDirs("")
		r.Must(err)
		for key, m := range manifests.All() {
			completeWhen, gates := workflowdef.CollectManifestVocabulary(m)
			for _, cw := range completeWhen {
				if !workflowdef.IsKnownCompleteWhen(cw) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: unknown complete_when %q", key, cw)
				}
			}
			for _, leaf := range gates {
				if !vocabulary.IsPredicate(leaf) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: unknown gate leaf %q", key, leaf)
				}
				if !reg.Has(leaf) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: gate %q is not a registered condition", key, leaf)
				}
			}
		}
	},
}}
