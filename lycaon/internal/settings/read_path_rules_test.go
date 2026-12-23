package settings

import (
	"path"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// Whatever spelling an agent could use for a file, a rule that would stop the
// call also withholds the file from text the host writes on its own account.
func TestReadPathRulesWithholdWhatTheGateWouldStop(t *testing.T) {
	root := projectroot.RootRef{ID: "lib", Label: "lib", Path: "/work/lib"}
	files := []string{"main.go", ".env", "private/key.go", "private/deep/key.go", "api/private.go", "deep/private/key.go"}
	for _, pattern := range []string{"private/**", "private/*", "**/private/**", "*.go", ".env", "@lib/private/**", "/work/lib/private/**", "api/private.go", "*", "**", "other/**"} {
		for _, effect := range []ApprovalEffect{ApprovalEffectDeny, ApprovalEffectAsk, ApprovalEffectAllow} {
			rule := ApprovalRule{Category: ApprovalCategoryPath, Pattern: pattern, Effect: effect}
			for _, layers := range []ApprovalRuleLayers{{Device: []ApprovalRule{rule}}, {Project: []ApprovalRule{rule}}} {
				for _, asks := range []bool{true, false} {
					rules := layers.ReadPathRules(asks)
					for _, rel := range files {
						want := false
						for _, spelling := range []string{rel, "@lib/" + rel, path.Join(root.Path, rel)} {
							action := hitl.ProposedAction{}
							action.Invocation.Files = []string{spelling}
							want = want || ruleMatches(rule, action)
						}
						want = want && (effect == ApprovalEffectDeny || effect == ApprovalEffectAsk && asks)
						if got := rules.Withholds(root, rel, false); got != want {
							t.Errorf("%s %s, asks %v: %s withheld %v, the gate stops it %v", effect, pattern, asks, rel, got, want)
						}
					}
				}
			}
		}
	}
}

func TestReadPathRulesCoverADirectoryWithItsContents(t *testing.T) {
	root := projectroot.RootRef{ID: "lib", Label: "lib", Path: "/work/lib"}
	for pattern, want := range map[string]bool{"private/**": true, "private": true, "*": true, "private/key.go": false, "other/**": false} {
		rules := ApprovalRuleLayers{Project: []ApprovalRule{{Category: ApprovalCategoryPath, Pattern: pattern, Effect: ApprovalEffectDeny}}}.ReadPathRules(true)
		if got := rules.Withholds(root, "private", true); got != want {
			t.Errorf("%s: directory withheld %v, want %v", pattern, got, want)
		}
	}
}
