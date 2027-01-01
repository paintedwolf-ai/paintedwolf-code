package workers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A row that changes project files without naming one obeys a project rule on
// writes, and a landing does its whole work when the rule is gone.
func TestProjectWriteRuleHoldsForCoordinatorChanges(t *testing.T) {
	f := newWorkerFlow(t, "coordinator-changes")
	const before, after = "package app\n", "package app\n\nvar Ready = true\n"
	f.seed("app.go", before)
	f.scripts.Push("implementer", writes("app.go", after), delivers("complete", "Edited app.go."))
	f.start("app", "implementer", "Edit app.go.", "app.go")
	f.drain()
	result := f.result("app", 1).ResultID

	rule := filepath.Join(f.dir, settingsoverlay.DirName(), "rules", "rules.yaml")
	testutil.FailErr(t, "create rules folder", os.MkdirAll(filepath.Dir(rule), 0o755))
	guards := f.h.Sessions.Manager.Coordinator.Guards
	changes := map[string]map[string]any{
		"landings.insert":       {"overlay_id": result},
		"workflow_saves.insert": {"workflow_id": "hotfix", "workflow_version": "1.0.0"},
	}
	testutil.FailErr(t, "write rule", os.WriteFile(rule, []byte("rules:\n  - when: tool_is_write\n    code: PROJECT_DENY_WRITE\n    message: blocked\n"), 0o644))
	for name, row := range changes {
		op, ok := recordrelations.OperationNamed(name)
		if !ok {
			t.Fatalf("no operation %s", name)
		}
		err := guards.BeforeRow(f.ctx, f.sess.ID, op, row)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ApprovalRuleDenied {
			t.Fatalf("%s under the rule = %v", name, err)
		}
	}
	f.wantPrimary("app.go", before)

	testutil.FailErr(t, "remove rule", os.Remove(rule))
	for name, row := range changes {
		op, _ := recordrelations.OperationNamed(name)
		testutil.FailErr(t, name+" without the rule", guards.BeforeRow(f.ctx, f.sess.ID, op, row))
	}
	f.land(result, nil)
	f.wantPrimary("app.go", after)
}
