package workers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	var reviewed []string
	f.call.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			reviewed = append(reviewed, filepath.FromSlash(change.Preview.Path))
		}
		return nil
	}
	manifest := filepath.Join(settingsoverlay.DirName(), "workflows", "hotfix", "workflow.yaml")
	policy := f.h.Sessions.Manager.Coordinator.Guards.Policy()
	changes := []struct {
		tool, path, before, after string
		args                      map[string]any
	}{
		{"promote_overlay", "app.go", before, after, map[string]any{"overlay_id": f.result("app", 1).ResultID}},
		{"workflow_persist", manifest, "", "id: hotfix",
			map[string]any{"workflow_id": "hotfix", "version": "1.0.0", "trigger": "/hotfix", "confirm": true}},
	}
	tried := map[string]bool{}
	for _, change := range changes {
		tried[change.tool] = true
	}
	for _, tool := range pathlessChanges(t) {
		if !tried[tool] {
			t.Errorf("no change is made with %s", tool)
		}
	}
	for _, change := range changes {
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
	// The worker's own change was reviewed where the worker made it.
	if want := []string{manifest}; !slices.Equal(reviewed, want) {
		t.Fatalf("reviewed files = %q, want %q", reviewed, want)
	}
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

// pathlessChanges are the tools whose every call changes files of which it
// names none, as the catalog declares them.
func pathlessChanges(t *testing.T) []string {
	t.Helper()
	catalog, err := nativemanifest.Load()
	testutil.FailErr(t, "load native catalog", err)
	names := slices.Clone(catalog.FileChanges.LandsWorkerFiles)
	for _, tool := range catalog.AllTools() {
		if slices.Contains(catalog.ExecutionCapabilities[tool], string(toolcontract.CapabilityFileChange)) && !slices.Contains(catalog.PathMutatingTools(), tool) {
			names = append(names, tool)
		}
	}
	return names
}
