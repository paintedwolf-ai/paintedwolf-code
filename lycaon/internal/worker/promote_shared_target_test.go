package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// The project replaces a folder with a link to another while a worker edits a file in both. Neither
// the automatic resolutions nor two explicit ones may land both edits: one is chosen, or nothing
// is written.
func TestPromoteChoosesOneOfTwoPathsToOneFile(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	for _, folder := range []string{"new", "old"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(source, folder), 0o755))
		testutil.FailErr(t, "seed "+folder, os.WriteFile(filepath.Join(source, folder, "a.txt"), []byte("base\n"), 0o644))
	}
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", source)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	dataDir := testbaseline.DataDir(t, database)
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	services := NewSQLServices(database, 4)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{}))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue", err)
	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken
	for _, folder := range []string{"new", "old"} {
		testutil.FailErr(t, "worker edits "+folder, os.WriteFile(filepath.Join(task.WorkspaceRoot, folder, "a.txt"), []byte(folder+" edit\n"), 0o644))
	}
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(source, "old")))
	testutil.FailErr(t, "link folder", os.Symlink("new", filepath.Join(source, "old")))

	service := &MergeService{Queue: queue, Branches: queue.Branches, Store: services.Promotions, DataDir: dataDir}
	preview, err := service.PreviewForSession(ctx, "parent", id, "full", nil)
	testutil.FailErr(t, "preview", err)
	if len(preview.Conflicts) != 2 || len(preview.CleanPaths) != 0 {
		t.Fatalf("preview conflicts = %+v, clean = %v", preview.Conflicts, preview.CleanPaths)
	}
	for _, conflict := range preview.Conflicts {
		if conflict.Reason != api.WorkerPromoteReasonSharedTarget {
			t.Fatalf("conflict = %+v", conflict)
		}
	}
	theirs := func(path string) api.WorkerPromoteResolution {
		return api.WorkerPromoteResolution{Path: path, Action: api.WorkerPromoteResolutionActionKeepTheirs}
	}
	for name, resolutions := range map[string][]api.WorkerPromoteResolution{
		"no resolution": nil,
		"both paths":    {theirs("new/a.txt"), theirs("old/a.txt")},
	} {
		_, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{Resolutions: resolutions})
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteConflict {
			t.Fatalf("%s: promote = %v", name, err)
		}
		if body, err := os.ReadFile(filepath.Join(source, "new", "a.txt")); err != nil || string(body) != "base\n" {
			t.Fatalf("%s: refused promotion left %q, %v", name, body, err)
		}
	}
	result, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
		theirs("old/a.txt"), {Path: "new/a.txt", Action: api.WorkerPromoteResolutionActionDrop},
	}})
	testutil.FailErr(t, "promote one path", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion = %+v", result)
	}
	if body, err := os.ReadFile(filepath.Join(source, "new", "a.txt")); err != nil || string(body) != "old edit\n" {
		t.Fatalf("landed %q, %v", body, err)
	}
}
