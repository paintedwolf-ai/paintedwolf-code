package catalogload

import (
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const policyGlob = "lycaon/config/packs/painted-wolf/*/policy/*.yaml"

var copyFields = []string{"what", "cause", "why", "fix", "instead", "message"}

var policyCopy = []invariants.Invariant{{
	// Rule copy uses only the frozen copy constructs and declared facts.
	Name:    "stock-policy-copy-uses-frozen-bindings",
	Claim:   "Stock policy copy must bind only declared facts.",
	Anchors: []invariants.Anchor{invariants.Func("internal/oarcore", "ParseCopy"), invariants.Func("internal/oar", "DeclaresCopyFact")},
	Check: func(r *invariants.Run) {
		rules := 0
		for _, rel := range r.Glob(policyGlob) {
			var doc map[string]any
			r.Must(yaml.Unmarshal(r.Bytes(rel), &doc))
			if _, isRule := doc["spec_version"]; !isRule {
				continue
			}
			rules++
			for _, key := range copyFields {
				field, _ := doc[key].(string)
				if !strings.Contains(field, "{{") && !strings.Contains(field, "{%") {
					continue
				}
				site := snib.InputSite{File: rel, Line: invariants.YAML(r, rel).Child(r, key).Node.Line, Key: key}
				bindings, err := oarcore.ParseCopy(field)
				if err != nil {
					r.ReportInput(site, "%s %s: illegal copy construct: %v", rel, key, err)
					continue
				}
				for _, b := range bindings {
					if !oar.DeclaresCopyFact(b.Name) {
						r.ReportInput(site, "%s %s: undeclared copy fact %s", rel, key, b.Name)
					}
				}
			}
		}
		r.Expect(rules, "policy rules")
	},
}, {
	// A shipped policy unit is reachable: a hint ships copy beyond its bare
	// code, and only a deprecated unit with a successor may never apply.
	Name:    "shipped-policy-units-are-reachable",
	Claim:   "Shipped policies must have reachable conditions and useful copy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/guidance", "NormalizeRejectCodeView")},
	Check: func(r *invariants.Run) {
		for _, rel := range r.Glob(policyGlob) {
			var unit struct {
				ID        string `yaml:"id"`
				Kind      string `yaml:"kind"`
				When      string `yaml:"when"`
				Status    string `yaml:"x-paintedwolf-status"`
				Successor string `yaml:"x-paintedwolf-successor"`
			}
			raw := r.Bytes(rel)
			r.Must(yaml.Unmarshal(raw, &unit))
			if unit.Kind == "hint" {
				var entry guidance.HintEntry
				r.Must(yaml.Unmarshal(raw, &entry))
				view := guidance.NormalizeRejectCodeView(unit.ID, entry)
				if view.What == unit.ID && view.Cause == "" && view.Why == "" && view.Fix == "" && view.Instead == "" {
					r.ReportInput(snib.InputSite{File: rel, Line: invariants.YAML(r, rel).Node.Line, Key: unit.ID}, "%s: hint ships no copy beyond its bare code", rel)
				}
			}
			retired := strings.TrimSpace(unit.Status) == "deprecated" && strings.TrimSpace(unit.Successor) != ""
			if strings.TrimSpace(unit.When) == "false" && !retired {
				r.ReportInput(snib.InputSite{File: rel, Line: invariants.YAML(r, rel).Child(r, "when").Node.Line, Key: unit.ID}, "%s: when 'false' is unreachable; the agent would receive the bare code %s", rel, unit.ID)
			}
		}
	},
}, {
	// Skill bodies name no spawnable agent: the spawn roster is injected
	// live, and a copied id drifts into DISALLOWED_AGENT.
	Name:    "bundled-skills-name-no-spawnable-agent",
	Claim:   "Stock skills must omit names of agents that can be spawned.",
	Anchors: []invariants.Anchor{invariants.Func("internal/spawn", "AmbientAllowedAgents")},
	Check: func(r *invariants.Run) {
		ids := spawn.AmbientAllowedAgents()
		r.Expect(len(ids), "spawnable agents")
		for _, file := range r.Glob(packRoot + "/*/skills/*/SKILL.md") {
			lines := strings.Split(r.Text(file), "\n")
			for _, id := range ids {
				word := regexp.MustCompile(`(?i)(^|[^a-z0-9_-])` + regexp.QuoteMeta(id) + `([^a-z0-9_-]|$)`)
				for i, line := range lines {
					if word.MatchString(line) {
						r.ReportInput(snib.InputSite{File: file, Line: i + 1, Key: id}, "skill %s names agent %s: %s", file, id, strings.TrimSpace(line))
					}
				}
			}
		}
	},
}}
