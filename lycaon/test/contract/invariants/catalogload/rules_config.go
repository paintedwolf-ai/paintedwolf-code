package catalogload

import (
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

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
		var cfg rules.RulesConfig
		r.Must(config.DecodeYAML(r.Bytes(rel), &cfg))
		out[rel] = &cfg
	}
	return out
}

func postureSite(r *invariants.Run, name string, i int, id string) snib.InputSite {
	rows := invariants.YAML(r, name).Child(r, "rules")
	return snib.InputSite{File: name, Line: rows.Node.Content[i].Line, Key: id}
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
	Name:    "rule-yaml-when-keys-are-implemented",
	Claim:   "Every YAML condition key must have a registered implementation and valid value.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "RegisterRuleConditions")},
	Check: func(r *invariants.Run) {
		reg := ruleConditions(r)
		for name, cfg := range postureRules(r) {
			for i, rule := range cfg.Rules {
				site := postureSite(r, name, i, rule.ID)
				if err := rules.ValidateWhen(reg, rule.When); err != nil {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: %v", name, rule.ID, err)
				}
				for key, raw := range rule.When {
					if !knownWhenKey(reg, key) {
						r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: unknown when key %s", name, rule.ID, key)
					}
					if val, _ := raw.(string); key == "posture_is" && !sessionposture.ValidSessionPosture(val) {
						r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: invalid posture_is %q", name, rule.ID, val)
					}
				}
			}
		}
	},
}, {
	Name:    "rule-canonical-when-matches-the-when-keys",
	Claim:   "Canonical conditions must use declared keys and permitted operators.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "CanonicalWhenLeaves"), invariants.Func("internal/boolexpr", "ValidateWhitelist")},
	Check: func(r *invariants.Run) {
		reg := ruleConditions(r)
		for name, cfg := range postureRules(r) {
			for i, rule := range cfg.Rules {
				site := postureSite(r, name, i, rule.ID)
				leaves, err := rules.CanonicalWhenLeaves(rule.When)
				if err != nil {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: %v", name, rule.ID, err)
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
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: parse %q: %v", name, rule.ID, canon, err)
					continue
				}
				if err := boolexpr.ValidateWhitelist(tree); err != nil {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: whitelist: %v", name, rule.ID, err)
				}
				for _, id := range boolexpr.CollectIdents(tree) {
					if !strings.HasPrefix(id, "posture_is_") && !knownWhenKey(reg, id) {
						r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s: canonical %q names the unknown key %s", name, rule.ID, canon, id)
					}
				}
			}
		}
	},
}, {
	Name:    "bundled-workflows-reference-implemented-predicates",
	Claim:   "Bundled workflow conditions must resolve to implemented predicates.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/validation", "ValidateBundled")},
	Check: func(r *invariants.Run) {
		reg := ruleConditions(r)
		set := declarations(r)
		for key, m := range set.resolved(r) {
			one := workflowdef.NewRegistry(map[string]workflowdef.Manifest{key: m})
			for _, diag := range workflowvalidation.ValidateBundled(reg, one, nil) {
				r.ReportInput(set.site(r, key), invariants.ID{Call: "check", Finding: "violation", Key: set.site(r, key).Key}, "%v", diag)
			}
		}
		for file, cfg := range postureRules(r) {
			for _, diag := range workflowvalidation.ValidateBundled(reg, nil, []*rules.RulesConfig{cfg}) {
				r.ReportInput(snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: diag.Field}, invariants.ID{Call: "check", Finding: "violation", Key: diag.Field}, "%v", diag)
			}
		}
	},
}, {
	Name:    "workflow-agents-declare-a-tools-policy",
	Claim:   "Workflow agents must explicitly declare their tool policy.",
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
			for i, agent := range doc.Agents {
				if strings.TrimSpace(agent.Tools) == "" {
					file := "lycaon/config/packs/painted-wolf/" + f.Rel
					rows := invariants.YAML(r, file).Child(r, "agents")
					r.ReportInput(snib.InputSite{File: file, Line: rows.Node.Content[i].Line, Key: agent.ID}, invariants.ID{Call: "check", Finding: "violation", Key: agent.ID}, "%s: agent %s declares no tools policy", f.Rel, agent.ID)
				}
			}
		}
		r.Expect(seen, "workflow manifests")
	},
}, {
	Name:    "bundled-manifest-postures-are-valid",
	Claim:   "Manifest posture values must be registered postures distinct from phase IDs.",
	Anchors: []invariants.Anchor{invariants.Func("internal/session/posture", "ValidSessionPosture")},
	Check: func(r *invariants.Run) {
		set := declarations(r)
		check := func(key, field, value string, m workflowdef.Manifest) {
			if !sessionposture.ValidSessionPosture(value) || contains(legacyPostures, value) {
				r.ReportInput(set.site(r, key), invariants.ID{Call: "check", Finding: "violation", Key: set.site(r, key).Key}, "%s %s = %q is not a current session posture", key, field, value)
			}
			if contains(m.Phases, value) {
				r.ReportInput(set.site(r, key), invariants.ID{Call: "check", Finding: "violation", Key: set.site(r, key).Key}, "%s %s = %q conflates a posture with a phase id", key, field, value)
			}
		}
		for key, m := range set.resolved(r) {
			if ip := strings.TrimSpace(m.InitialPosture); ip != "" {
				check(key, "initial_posture", ip, m)
			}
			for _, def := range m.PhaseDefs {
				if sp := strings.TrimSpace(def.OnEnter.SetPosture); sp != "" {
					check(key, "on_enter.set_posture on "+def.ID, sp, m)
				}
			}
		}
	},
}, {
	Name:    "bundled-manifest-vocabulary-is-registered",
	Claim:   "Completion predicates and gate leaves must have registered meanings.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "CollectManifestVocabulary")},
	Check: func(r *invariants.Run) {
		reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
		r.Must(err)
		eachPhase(r, func(site snib.InputSite, phase workflowdef.PhaseDef) {
			completeWhen, gates := workflowdef.CollectManifestVocabulary(workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{phase}})
			for _, cw := range completeWhen {
				if !workflowdef.IsKnownCompleteWhen(cw) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "unknown complete_when %q", cw)
				}
			}
			for _, leaf := range gates {
				if !vocabulary.IsPredicate(leaf) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "unknown gate leaf %q", leaf)
				}
				if !reg.Has(leaf) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "gate %q is not a registered condition", leaf)
				}
			}
		})
	},
}}
