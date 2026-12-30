package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPathRuleKeepsLiteralNamesDistinct(t *testing.T) {
	root := t.TempDir()
	names := []string{"a", "a ", " a", "a\t"}
	for _, name := range names {
		testutil.FailErr(t, "create file", os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		t.Run(string(effect), func(t *testing.T) {
			stageBundledApprovalsYAML(t, "rules:\n  - {category: path, pattern: ' a ', effect: "+string(effect)+"}\n")
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "open approvals", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, name := range names {
				result, err := gate.Evaluate(t.Context(), hitl.ProposedAction{
					Scope:      hitl.ActionScope{ProjectDir: root},
					Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{name}},
				})
				testutil.FailErr(t, "evaluate path rule", err)
				want := name == "a"
				if result.Denied != (want && effect == settings.ApprovalEffectDeny) || (len(result.MatchedRules) != 0) != want || want && effect == settings.ApprovalEffectAsk && !result.Required() {
					t.Errorf("read of %q: %+v", name, result)
				}
			}
		})
	}
}
