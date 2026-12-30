package catalogload

import (
	"regexp"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// promptCodeRE finds a literal hint code a prompt template names.
var promptCodeRE = regexp.MustCompile(`(?m)Code:\s+([A-Z][A-Z0-9_]+)`)

var guidanceCodes = []invariants.Invariant{
	{
		Name:    "prompt-hint-codes-registered",
		Claim:   "Prompt hint references must resolve to registered codes.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/platform/agents/prompts")},
		Check: func(r *invariants.Run) {
			cfg := invariants.HintConfig(r.Corpus)
			for _, f := range r.Tree("lycaon/config/packs/painted-wolf/platform/agents/prompts", ".md") {
				for i, line := range strings.Split(f.Text(), "\n") {
					if strings.Contains(line, "Code: {{") {
						continue
					}
					for _, m := range promptCodeRE.FindAllStringSubmatch(line, -1) {
						if _, ok := cfg.HintCodes[m[1]]; !ok {
							r.ReportInput(snib.InputSite{File: "lycaon/config/packs/painted-wolf/platform/agents/prompts/" + f.Rel, Line: i + 1, Key: m[1]}, invariants.ID{Call: "check", Finding: "violation", Key: m[1]}, "prompts/%s names unregistered Code: %s", f.Rel, m[1])
						}
					}
				}
			}
		},
	},
	{
		Name:    "posture-rule-deny-codes-registered-or-namespaced",
		Claim:   "Posture denials must be registered codes or valid namespaced denials.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/platform/host/posture-rules")},
		Check: func(r *invariants.Run) {
			cfg := invariants.HintConfig(r.Corpus)
			for name, rulesCfg := range postureRules(r) {
				for i, rule := range rulesCfg.Rules {
					code := rule.Then.Deny.Code
					if _, known := cfg.HintCodes[code]; !known && !postureNamespaced(code) {
						r.ReportInput(postureSite(r, name, i, rule.ID), invariants.ID{Call: "check", Finding: "violation", Key: postureSite(r, name, i, rule.ID).Key}, "%s rule %s denies with unknown code %q", name, rule.ID, code)
					}
				}
			}
		},
	},
	{
		Name:    "policy-codes-say-what-happened",
		Claim:   "Every policy code says what happened, so no rejection reaches the reader as a bare code.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/platform/policy")},
		Check: func(r *invariants.Run) {
			for code, entry := range invariants.HintConfig(r.Corpus).HintCodes {
				if strings.TrimSpace(entry.Message) == "" && strings.TrimSpace(entry.What) == "" {
					r.ReportInput(invariants.HintSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: invariants.HintSite(r, code).Key}, "policy %s has neither a message nor a what", code)
				}
			}
		},
	},
}

// postureNamespaced reports a deny code outside the registry by design.
func postureNamespaced(code string) bool {
	return code == "DISALLOWED_AGENT" || strings.HasPrefix(code, "WORKFLOW_") || strings.Contains(code, "_POSTURE_")
}
