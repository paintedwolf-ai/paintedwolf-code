package settings_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func writeRule(category settings.ApprovalCategory, pattern string, effect settings.ApprovalEffect) settings.ApprovalRule {
	return settings.ApprovalRule{Category: category, Pattern: pattern, Effect: effect}
}

func TestLaunchWriteRulesFollowApprovalRules(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	never := true
	rules := []settings.ApprovalRule{
		writeRule(settings.ApprovalCategoryPath, "*.gen.ts", settings.ApprovalEffectDeny),
		writeRule(settings.ApprovalCategoryPath, "*.sql", settings.ApprovalEffectAsk),
		writeRule(settings.ApprovalCategoryPath, "*.md", settings.ApprovalEffectAllow),
		writeRule(settings.ApprovalCategoryTool, "command", settings.ApprovalEffectDeny),
	}
	write := settings.ApprovalCategoryTool
	for _, tc := range []struct {
		name string
		cfg  settings.ApprovalConfig
		want confine.WriteRules
	}{
		{"files", settings.ApprovalConfig{Rules: rules}, confine.WriteRules{Refused: []string{"*.gen.ts"}, Reviewed: []string{"*.sql"}}},
		{"prompts off", settings.ApprovalConfig{Rules: append(rules, writeRule(write, "write", settings.ApprovalEffectAsk)), NeverAsk: &never}, confine.WriteRules{Refused: []string{"*.gen.ts"}}},
		{"every write refused", settings.ApprovalConfig{Rules: []settings.ApprovalRule{writeRule(write, "write", settings.ApprovalEffectDeny)}}, confine.WriteRules{Folders: "tool: write"}},
		{"every write asked", settings.ApprovalConfig{Rules: []settings.ApprovalRule{writeRule(write, "write", settings.ApprovalEffectAsk)}}, confine.WriteRules{Asked: "tool: write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "open approvals", err)
			testutil.FailErr(t, "store rules", store.PutGlobal(tc.cfg))
			ruler := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(hitl.LaunchWriteRuler)
			if got := ruler.LaunchWriteRules(t.Context(), "", ""); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("rules = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A path that a call asks to write is answered by the rule that would hold the
// program, in every attached folder and nowhere else.
func TestWritePathRuleNamesTheRuleThatHolds(t *testing.T) {
	first, second, outside := t.TempDir(), t.TempDir(), t.TempDir()
	exact := filepath.Join(outside, "cache")
	layers := settings.ApprovalRuleLayers{
		Device: []settings.ApprovalRule{
			writeRule(settings.ApprovalCategoryPath, "*.ts", settings.ApprovalEffectAsk),
			writeRule(settings.ApprovalCategoryPath, exact, settings.ApprovalEffectAsk),
		},
		Project: []settings.ApprovalRule{writeRule(settings.ApprovalCategoryPath, "gen/**", settings.ApprovalEffectDeny)},
	}
	for path, want := range map[string]settings.ApprovalEffect{
		filepath.Join(first, "src", "a.ts"):  settings.ApprovalEffectAsk,
		filepath.Join(second, "src", "a.ts"): settings.ApprovalEffectAsk,
		filepath.Join(second, "gen", "a.ts"): settings.ApprovalEffectDeny,
		filepath.Join(first, "src", "a.go"):  "",
		filepath.Join(first, ".git", "a.ts"): "",
		filepath.Join(outside, "a.ts"):       "",
		exact:                                settings.ApprovalEffectAsk,
	} {
		if rule, matched := settings.EvaluateWritePathRuleLayers(layers, path, []string{first, second}); matched != (want != "") || rule.Effect != want {
			t.Errorf("%s: rule = %+v, want %q", path, rule, want)
		}
	}
}
