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
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s %s: illegal copy construct: %v", rel, key, err)
					continue
				}
				for _, b := range bindings {
					if !oar.DeclaresCopyFact(b.Name) {
						r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s %s: undeclared copy fact %s", rel, key, b.Name)
					}
				}
			}
		}
		r.Expect(rules, "policy rules")
	},
}, {
	Name:    "shipped-policy-units-are-reachable",
	Claim:   "Shipped policies must have reachable conditions and useful copy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/guidance", "NormalizeRejectCodeView")},
	Check: func(r *invariants.Run) {
		for _, rel := range r.Glob(policyGlob) {
			var unit struct {
				ID   string `yaml:"id"`
				Kind string `yaml:"kind"`
				When string `yaml:"when"`
			}
			raw := r.Bytes(rel)
			r.Must(yaml.Unmarshal(raw, &unit))
			if unit.Kind == "hint" {
				var entry guidance.HintEntry
				r.Must(yaml.Unmarshal(raw, &entry))
				view := guidance.NormalizeRejectCodeView(unit.ID, entry)
				if view.What == unit.ID && view.Cause == "" && view.Why == "" && view.Fix == "" && view.Instead == "" {
					r.ReportInput(snib.InputSite{File: rel, Line: invariants.YAML(r, rel).Node.Line, Key: unit.ID}, invariants.ID{Call: "check", Finding: "violation", Key: unit.ID}, "%s: hint ships no copy beyond its bare code", rel)
				}
			}
			if strings.TrimSpace(unit.When) == "false" {
				r.ReportInput(snib.InputSite{File: rel, Line: invariants.YAML(r, rel).Child(r, "when").Node.Line, Key: unit.ID}, invariants.ID{Call: "check", Finding: "violation", Key: unit.ID}, "%s: when 'false' is unreachable; the agent would receive the bare code %s", rel, unit.ID)
			}
		}
	},
}, {
	// The spawn roster is injected live, so a copied ID goes stale.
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
						r.ReportInput(snib.InputSite{File: file, Line: i + 1, Key: id}, invariants.ID{Call: "check", Finding: "violation", Key: id}, "skill %s names agent %s: %s", file, id, strings.TrimSpace(line))
					}
				}
			}
		}
	},
}}
