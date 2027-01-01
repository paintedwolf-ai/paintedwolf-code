package workers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// A worker's own writes go to its private copy of the project, where the
// project's rule holds too.
func TestAProjectRuleHoldsForAWorkersWrites(t *testing.T) {
	for _, ruled := range []bool{false, true} {
		t.Run(fmt.Sprintf("rule=%t", ruled), func(t *testing.T) {
			f := newWorkerFlow(t, "worker-writes", func(dir string) {
				if !ruled {
					return
				}
				rules := filepath.Join(dir, settingsoverlay.DirName(), "rules")
				testutil.FailErr(t, "create rules folder", os.MkdirAll(rules, 0o755))
				testutil.FailErr(t, "write rule", os.WriteFile(filepath.Join(rules, "rules.yaml"), []byte("rules:\n  - when: tool_is_write\n    code: PROJECT_DENY_WRITE\n    message: blocked\n"), 0o644))
			})
			f.seed("app.go", "package app\n")
			write := writes("app.go", "package app\n\nvar Ready = true\n")
			f.scripts.Push("implementer", write, delivers("complete", "Edited app.go."))
			f.start("app", "implementer", "Edit app.go.", "app.go")
			f.drain()
			codes := toolResultByCallID(t, f, f.worker("app").Worker.ChildSessionID, write.ID).Codes
			if refused := slices.Contains(codes, policycode.ApprovalRuleDenied.String()); refused != ruled {
				t.Fatalf("the worker's write ended with %v", codes)
			}
		})
	}
}
