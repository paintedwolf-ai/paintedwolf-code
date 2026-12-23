package worker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// promotableInstructions is a worker result that changed the agent instructions
// and one source file, over a primary that also moved the instructions when diverged.
func promotableInstructions(t *testing.T, diverged bool) (*worker.MergeService, *api.WorkerTask) {
	t.Helper()
	primary := t.TempDir()
	testutil.FailErr(t, "seed instructions", os.WriteFile(filepath.Join(primary, "AGENTS.md"), []byte("base\n"), 0o644))
	baseline := workspaceBaselinePath(t, primary)
	if diverged {
		testutil.FailErr(t, "diverge instructions", os.WriteFile(filepath.Join(primary, "AGENTS.md"), []byte("primary\n"), 0o644))
	}
	branch := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-review")
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "edit instructions", os.WriteFile(filepath.Join(branch, "AGENTS.md"), []byte("worker\n"), 0o644))
	testutil.FailErr(t, "add source", os.WriteFile(filepath.Join(branch, "main.txt"), []byte("worker\n"), 0o644))
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-review", ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: branch, WorkspaceBaselinePath: baseline,
		MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete, Scope: &scope,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	return &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task}, Store: &mergeStoreStub{},
		Reject: mergeRejectFmt(t), DataDir: t.TempDir(),
	}, task
}

func TestPromotionReviewsOnlyContentItsCallerSupplies(t *testing.T) {
	merged := []api.WorkerPromoteResolution{{Path: "AGENTS.md", Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "merged\n"}}
	refusal := errors.New("refused by review")

	t.Run("worker changes were reviewed when the worker made them", func(t *testing.T) {
		svc, task := promotableInstructions(t, false)
		_, err := svc.PromoteReviewedOverlay(t.Context(), "parent-1", task.ID, api.PromoteOverlayInput{}, func(_ context.Context, files []worker.AuthoredResolution) error {
			t.Errorf("reviewed again: %+v", files)
			return nil
		})
		testutil.FailErr(t, "promote", err)
		assertFileContent(t, filepath.Join(task.WorkspacePath, "AGENTS.md"), "worker\n")
	})
	t.Run("refused content leaves the project unchanged", func(t *testing.T) {
		svc, task := promotableInstructions(t, true)
		_, err := svc.PromoteReviewedOverlay(t.Context(), "parent-1", task.ID, api.PromoteOverlayInput{Resolutions: merged}, func(context.Context, []worker.AuthoredResolution) error {
			return refusal
		})
		if !errors.Is(err, refusal) {
			t.Fatalf("promote err = %v", err)
		}
		assertFileContent(t, filepath.Join(task.WorkspacePath, "AGENTS.md"), "primary\n")
		if _, err := os.Lstat(filepath.Join(task.WorkspacePath, "main.txt")); !os.IsNotExist(err) {
			t.Fatalf("refused promotion landed another file: %v", err)
		}
	})
	t.Run("admitted content lands after one review", func(t *testing.T) {
		svc, task := promotableInstructions(t, true)
		target := filepath.Join(task.WorkspacePath, "AGENTS.md")
		reviews := 0
		_, err := svc.PromoteReviewedOverlay(t.Context(), "parent-1", task.ID, api.PromoteOverlayInput{Resolutions: merged}, func(_ context.Context, files []worker.AuthoredResolution) error {
			reviews++
			if len(files) != 1 || files[0].Path != target || string(files[0].Before) != "primary\n" || string(files[0].After) != "merged\n" || !files[0].Exists {
				t.Errorf("reviewed = %+v", files)
			}
			assertFileContent(t, target, "primary\n")
			return nil
		})
		testutil.FailErr(t, "promote", err)
		if reviews != 1 {
			t.Fatalf("reviews = %d", reviews)
		}
		assertFileContent(t, target, "merged\n")
	})
	t.Run("content over a file that moved is reviewed again", func(t *testing.T) {
		svc, task := promotableInstructions(t, true)
		target := filepath.Join(task.WorkspacePath, "AGENTS.md")
		var seen []string
		_, err := svc.PromoteReviewedOverlay(t.Context(), "parent-1", task.ID, api.PromoteOverlayInput{Resolutions: merged}, func(_ context.Context, files []worker.AuthoredResolution) error {
			seen = append(seen, string(files[0].Before))
			if len(seen) == 1 {
				testutil.FailErr(t, "move primary", os.WriteFile(target, []byte("moved\n"), 0o644))
			}
			return nil
		})
		testutil.FailErr(t, "promote", err)
		if len(seen) != 2 || seen[0] != "primary\n" || seen[1] != "moved\n" {
			t.Fatalf("reviewed over %q", seen)
		}
	})
}
