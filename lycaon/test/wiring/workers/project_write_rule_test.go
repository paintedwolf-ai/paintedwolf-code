package workers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A coordinator call that changes project files without naming one obeys a
// project rule on writes, and does its whole work when the rule is gone.
func TestProjectWriteRuleHoldsForCoordinatorChanges(t *testing.T) {
	f := newWorkerFlow(t, "coordinator-changes")
	const before, after = "package app\n", "package app\n\nvar Ready = true\n"
	f.seed("app.go", before)
	f.scripts.Push("implementer", writes("app.go", after), delivers("complete", "Edited app.go."))
	f.start("app", "implementer", "Edit app.go.", "app.go")
	f.drain()
	f.run("workflow_compose", map[string]any{"manifest_yaml": `id: hotfix
version: 1.0.0
extends: plan@1.0.0
initial_posture: spec
agents:
  - { id: plan-writer, tools: profile }
  - { id: implementer, tools: profile }
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: gates_satisfied
    gates:
      - delegation_closeout_complete
      - evidence_passed:verify
`})
	rule := filepath.Join(f.dir, settingsoverlay.DirName(), "rules", "rules.yaml")
	testutil.FailErr(t, "create rules folder", os.MkdirAll(filepath.Dir(rule), 0o755))
	policy := f.h.Sessions.Manager.Coordinator.Guards.Policy()
	for _, change := range []struct {
		tool, path, before, after string
		args                      map[string]any
	}{
		{"promote_overlay", "app.go", before, after, map[string]any{"overlay_id": f.result("app", 1).ResultID}},
		{"workflow_persist", filepath.Join(settingsoverlay.DirName(), "workflows", "hotfix", "workflow.yaml"), "", "id: hotfix",
			map[string]any{"workflow_id": "hotfix", "version": "1.0.0", "trigger": "/hotfix", "confirm": true}},
	} {
		testutil.FailErr(t, "write rule", os.WriteFile(rule, []byte("rules:\n  - when: tool_is_write\n    code: PROJECT_DENY_WRITE\n    message: blocked\n"), 0o644))
		err := policy.EvaluateInvoke(f.ctx, f.sess, change.tool, change.args)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ApprovalRuleDenied {
			t.Fatalf("%s under the rule = %v", change.tool, err)
		}
		f.wantPrimary(change.path, change.before)

		testutil.FailErr(t, "remove rule", os.Remove(rule))
		testutil.FailErr(t, change.tool+" without the rule", policy.EvaluateInvoke(f.ctx, f.sess, change.tool, change.args))
		f.run(change.tool, change.args)
		if got, _ := f.primary(change.path); !strings.Contains(got, change.after) {
			t.Fatalf("%s left %s = %q, want %q in it", change.tool, change.path, got, change.after)
		}
	}
}
