package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/session"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

func TestFilteredPreviewKeepsPathAdviceOutOfWholeResultPlan(t *testing.T) {
	for _, tc := range []struct {
		name, siblingY string
		order          api.WorkerPromoteOrderKind
		newSibling     bool
		refusal        bool
	}{
		{"unresolved", "other", api.WorkerPromoteOrderSequential, false, false},
		{"both resolved", "base", api.WorkerPromoteOrderCleanAfter, false, false},
		{"refused", "base", api.WorkerPromoteOrderCleanAfter, false, true},
		{"new sibling before preview", "base", api.WorkerPromoteOrderCleanAfter, true, false},
		{"new sibling before refusal", "base", api.WorkerPromoteOrderCleanAfter, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			files := func(x, y string) map[string][]byte {
				return map[string][]byte{"x": []byte(x + "\n"), "y": []byte(y + "\n")}
			}
			f := overlayNewSQLFixture(t, files("base", "base"))
			paths := []string{"x", "y"}
			f.seedPendingWorker(t, "chosen", paths, files("worker", "worker"), nil)
			overlayWriteFiles(t, f.primary, files("current", "current"))
			f.seedPendingWorker(t, "sibling", paths, files("base", tc.siblingY), nil)
			f.merge.Sessions = f.svcs.Tasks
			names := namer{"sibling": {Handle: "first"}, "chosen": {Handle: "second"}}
			f.merge.Names = names
			cache := promotionstate.New()
			f.merge.Reconcile = cache
			latest := map[string]overlayplan.LatestResult{"chosen": {Handle: "second"}, "sibling": {Handle: "first"}}
			cache.SetLatestResults(func(context.Context, string) (map[string]overlayplan.LatestResult, error) {
				return latest, nil
			})
			cache.SetResultFiles(f.merge.ResultFiles)
			checkPlan := func(want api.WorkerPromoteOrderKind) {
				t.Helper()
				tasks, err := f.svcs.Tasks.ListPendingOverlayPromote(ctx, f.parent)
				testutil.FailErr(t, "list pending results", err)
				plan, err := cache.MergePlan()(ctx, f.parent, tasks)
				testutil.FailErr(t, "build merge plan", err)
				for _, entry := range plan.Entries {
					if entry.OverlayID == "second" {
						if entry.PreviewStale != (want == "") || entry.PromoteOrder != want || (want == "" && len(entry.PromoteAfter)+len(entry.BlockedBy)+len(entry.ConflictPaths)+len(entry.CleanPaths) != 0) {
							t.Errorf("plan for order %q = %+v", want, entry)
						}
						return
					}
				}
				t.Fatal("selected result missing from plan")
			}
			checkPart := func(out api.WorkerMergeResult, order api.WorkerPromoteOrderKind, after ...string) {
				t.Helper()
				if out.PromoteOrder != "" || len(out.PromoteAfter)+len(out.BlockedBy) != 0 {
					t.Errorf("partial order %q, after %v, before %v", out.PromoteOrder, out.PromoteAfter, out.BlockedBy)
				}
				if len(out.PathStatus) != 1 || out.PathStatus[0].Path != "x" || out.PathStatus[0].PromoteOrder != order || !slices.Equal(out.PathStatus[0].PromoteAfter, after) {
					t.Fatalf("lost path advice %+v", out.PathStatus)
				}
			}
			preview := func(paths ...string) api.WorkerMergeResult {
				t.Helper()
				out, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", paths)
				testutil.FailErr(t, "preview result", err)
				return out
			}
			checkPart(preview("x"), api.WorkerPromoteOrderCleanAfter, "first")
			checkPlan("")
			for _, out := range []api.WorkerMergeResult{preview(), preview("y", "x", "x")} {
				if out.PromoteOrder != tc.order {
					t.Fatalf("complete order = %q, want %q", out.PromoteOrder, tc.order)
				}
			}
			checkPlan(tc.order)
			if tc.newSibling {
				f.seedPendingWorker(t, "late", []string{"x"}, map[string][]byte{"x": []byte("late\n")}, nil)
				names["late"] = workerrecords.JobNames{Handle: "third"}
				latest["late"] = overlayplan.LatestResult{Handle: names["late"].Handle}
			}
			var out api.WorkerMergeResult
			if tc.refusal {
				var err error
				out, err = f.merge.PromoteOverlay(ctx, f.parent, "chosen", api.PromoteOverlayInput{
					Resolutions: []api.WorkerPromoteResolution{{Path: "y", Content: "resolved\n"}},
				})
				if err == nil {
					t.Fatal("saved with x unresolved")
				}
			} else {
				out = preview("x")
			}
			if tc.newSibling {
				checkPart(out, api.WorkerPromoteOrderSequential)
			} else {
				checkPart(out, api.WorkerPromoteOrderCleanAfter, "first")
			}
			checkPlan("")
			preview()
			overlayWriteFiles(t, f.primary, map[string][]byte{"y": []byte("different\n")})
			preview("x")
			checkPlan("")
		})
	}
}

// A baseline can still change between assessment and settlement.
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
