package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A rule on a path in the project holds for that file however the tool spells
// it, and for no other file.
func TestPathRuleHoldsForEverySpellingOfAProjectFile(t *testing.T) {
	project := fspath.CanonicalPath(t.TempDir())
	saved := filepath.Join(project, "saved", "deep", "report.txt")
	spellings := map[string]struct{ named, resolved string }{
		"relative":                  {"saved/deep/report.txt", ""},
		"absolute":                  {saved, ""},
		"relative to the folder":    {"report.txt", saved},
		"with a step back":          {filepath.Dir(saved) + "/../deep/report.txt", ""},
		"absolute and resolved too": {saved, saved},
	}
	for _, rule := range []struct {
		pattern string
		matches bool
	}{
		{"saved/**", true},
		{"saved/deep/*.txt", true},
		{"**/report.txt", true},
		{"report.txt", true},
		{"other/**", false},
		{"deep/**", false},
		{"saved/*.md", false},
	} {
		for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectDeny, settings.ApprovalEffectAsk} {
			stageBundledApprovals(t, []settings.ApprovalRule{{Category: settings.ApprovalCategoryPath, Pattern: rule.pattern, Effect: effect}})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for name, file := range spellings {
				invocation := hitl.ActionInvocation{Tool: "edit", Files: []string{file.named}}
				if file.resolved != "" {
					invocation.ResolvedFiles = []string{file.resolved}
				}
				result, err := gate.Evaluate(t.Context(), hitl.ProposedAction{Invocation: invocation, Scope: hitl.ActionScope{ProjectDir: project}})
				testutil.FailErr(t, "evaluate", err)
				got := result.Required()
				if effect == settings.ApprovalEffectDeny {
					got = result.Denied
				}
				if got != rule.matches {
					t.Errorf("%s %s on %s (%s) = %v, want %v", effect, rule.pattern, file.named, name, got, rule.matches)
				}
			}
		}
	}
}
