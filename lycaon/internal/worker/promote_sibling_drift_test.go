package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/textfile"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteExcludesUnchangedSiblingPath(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-main")

	mustWrite := func(root, rel, content string) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "MkdirAll "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "WriteFile "+rel, os.WriteFile(abs, []byte(content), 0o644))
	}

	const (
		mainNew        = "import arcade\n\nclass Game:\n    pass\n"
		constantsFixed = "SCREEN_WIDTH = 1200\nSCREEN_HEIGHT = 900\nFPS = 60\n"
		constantsStale = "SCREEN_WIDTH = 1200\nSCREEN_HEIGHT = 900\n"
	)

	mustWrite(primary, "space_pacifism/constants.py", constantsStale)
	mustWrite(overlay, "space_pacifism/constants.py", constantsStale)
	baseline := testbaseline.Capture(t, "root", overlay)

	mustWrite(overlay, "space_pacifism/main.py", mainNew)
	mustWrite(primary, "space_pacifism/constants.py", constantsFixed)

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"space_pacifism/main.py"}}

	task := &api.WorkerTask{
		AgentType:             "implementer",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		ChildSessionID:        "child-1",
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	deps := ChangeReportDeps{
		Messages: func(context.Context, string) ([]api.Message, error) {
			return []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "write", Args: map[string]any{"path": "space_pacifism/main.py"}}}},
				{Role: api.MessageRoleTool, Content: `{"ok":true}`},
			}, nil
		},
	}

	report := BuildChangeReport(ctx, *task, deps)
	if len(report.ChangedPaths) != 1 || report.ChangedPaths[0] != "space_pacifism/main.py" {
		t.Fatalf("ChangedPaths = %v, want [space_pacifism/main.py]", report.ChangedPaths)
	}

	assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: "sess"}, task, report.ChangedPaths)
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(assessment.Conflicts) != 0 {
		t.Fatalf("expected no conflicts, got %+v", assessment.Conflicts)
	}
	if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "space_pacifism/main.py" {
		t.Fatalf("CleanPaths = %v, want [space_pacifism/main.py]", assessment.CleanPaths)
	}
}

func TestLandingRechecksUnsettledWorkerPaths(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprint(empty), func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			w.write("before/child")
			f.completeUnsealed(t, task)
			svc := newMergeServiceForFixture(t, f)
			ctx := t.Context()
			work, err := svc.resolvePromoteWork(ctx, "", task.ID, false)
			testutil.FailErr(t, "open result", err)
			defer work.lease.Release()
			work.hostDir = promoteTestDir(t, svc, work.task)
			if work.checkpointID != "" {
				t.Fatal("expected a mutable baseline")
			}
			if empty {
				w.writeBytes("before/child", []byte("original\n"))
				work.paths, err = session.InspectOverlayChanges(ctx, work.task, work.roots, "")
				testutil.FailErr(t, "inspect empty result", err)
				if len(work.paths) != 0 {
					t.Fatalf("expected empty result: %v", work.paths)
				}
				w.write("late")
				out, err := svc.finalizeEmptyPromote(ctx, work, nil, "")
				testutil.FailErr(t, "settle empty result", err)
				if out.Status != api.WorkerMergeStatusPending || !slices.Contains(out.CleanPaths, "late") {
					t.Fatalf("lost pending change: %+v", out)
				}
			} else {
				in := api.PromoteOverlayInput{}
				plans, applied, _, err := svc.preparePromoteOverlayPlans(ctx, work, in)
				testutil.FailErr(t, "plan", err)
				work.targets, err = promotionTargets(work.task, work.roots, work.paths)
				testutil.FailErr(t, "capture", err)
				w.write("late")
				if _, err := svc.applyPromoteOverlayPlans(ctx, work, in, plans, applied); err == nil {
					t.Fatal("accepted an incomplete plan")
				}
			}
			pending, ok := f.queue.reads.Get(task.ID)
			if !ok || pending.MergeStatus != api.WorkerMergeStatusPending {
				t.Fatalf("lost pending worker: %+v", pending)
			}
			assertFileHolds(t, filepath.Join(f.source, "before", "child"), "original\n")
			if _, err := os.Stat(filepath.Join(f.source, "late")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unplanned path: %v", err)
			}
		})
	}
}

// completeUnsealed stores the pending result left by ErrOverlayBudgetExceeded.
func (f *layeredWorkerFixture) completeUnsealed(t *testing.T, task *api.WorkerTask) {
	t.Helper()
	done, err := f.queue.store.CompleteJob(t.Context(), deliveryPending, task.ID, api.WorkerResult{Status: "complete"}, task.ClaimToken, api.WorkerMergeStatusPending, "", "", "")
	testutil.FailErr(t, "store unsealed result", err)
	if !done.Committed || done.Suspended {
		t.Fatal("unsealed result not pending")
	}
}

func (p PromoteRoots) WritePrimaryBytes(task *api.WorkerTask, qualifiedPath string, content []byte) error {
	qualifiedPath = filepath.ToSlash(strings.TrimSpace(qualifiedPath))
	if qualifiedPath == "" || qualifiedPath == "." || sandbox.HasParentTraversal(qualifiedPath) {
		return nil
	}
	id, err := p.locateIdentity(task, qualifiedPath)
	if err != nil {
		return err
	}
	return p.writePrimaryBytesAt(task, id.RootID, id.ScopeRel, content, nil, nil)
}

func (p PromoteRoots) WritePrimaryText(task *api.WorkerTask, qualifiedPath, content, encoding string) error {
	raw, err := textfile.EncodeBounded(content, encoding,
		textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	if err != nil {
		return err
	}
	return p.WritePrimaryBytes(task, qualifiedPath, raw)
}
