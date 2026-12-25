package rules_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A project rule on writes covers each call that changes project files, and only those.
func TestProjectWriteRuleCoversDeclaredWrites(t *testing.T) {
	engine := newBundledPostureEngine(t)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "register rule conditions", rules.RegisterRuleConditions(reg))
	dir := t.TempDir()
	rulesDir := rules.ProjectRulesDir(dir)
	testutil.FailErr(t, "create rules folder", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write rule", os.WriteFile(filepath.Join(rulesDir, "custom.yaml"), []byte("rules:\n  - when: tool_is_write\n    code: "+projectDeclaredCode+"\n    message: project blocks write\n"), 0o644))
	overlay := rules.NewProjectRulesOverlay(reg, sessionCatalog{})
	testutil.FailErr(t, "warm overlay", overlay.WarmOverlays([]string{dir}))
	engine.Overlay = overlay
	settingsApply := true
	engine.ProjectSettingsApply = func(context.Context, string) bool { return settingsApply }

	for _, call := range []struct {
		tool   string
		args   map[string]any
		writes bool
	}{
		{"render_view", map[string]any{"markup": "<p>x</p>", "mime": "text/html", "dest": "shot.png"}, true},
		{"render_view", map[string]any{"markup": "<p>x</p>", "mime": "text/html"}, false},
		{"workflow_persist", map[string]any{"workflow_id": "hotfix", "version": "1.0.0", "confirm": true}, true},
		{"promote_overlay", map[string]any{"overlay_id": "result-1"}, true},
		{"preview_overlay", map[string]any{"overlay_id": "result-1"}, false},
	} {
		for _, settingsApply = range []bool{true, false} {
			outcome, err := engine.Evaluate(t.Context(), rules.EvalContext{EvalContext: conditions.EvalContext{
				SessionPosture: api.SessionPostureBuild, ToolName: call.tool, ToolArgs: call.args, ProjectDir: dir, ProjectID: "p1",
			}})
			testutil.FailErr(t, "evaluate "+call.tool, err)
			refused := !outcome.Allowed && outcome.Code == policycode.ApprovalRuleDenied
			if refused != (call.writes && settingsApply) {
				t.Errorf("%s %v with the rule applied=%t: refused = %t (%v)", call.tool, call.args, settingsApply, refused, outcome.Code)
			}
		}
	}
}
