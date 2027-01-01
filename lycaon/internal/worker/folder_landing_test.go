package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker of a chat in the second of two folders changes the same relative path
// in both. The chat reads the bare name as its own folder's file, and a result
// lands only where that folder still is.
func TestAResultNamesAndReachesTheChatsOwnFolder(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	database := testdbfixture.Open(t, "store.db")
	for id, dir := range map[string]string{"first-id": first, "second-id": second} {
		testutil.FailErr(t, "make folder", os.Mkdir(dir, 0o755))
		testutil.FailErr(t, "seed folder", os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(id), 0o644))
	}
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "first-id", first)
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "second-id", second)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	projects := project.NewSQLRegistry(database)
	p, err := projects.Get(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "load project", err)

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
	task := api.WorkerTask{ParentSessionID: "parent", AgentType: "implementer", Prompt: "edit", Brief: "edit",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}}
	testutil.FailErr(t, "take the chat's folders", ApplyEnqueueDefaults(&task, project.ScopeFromToolContext(p.ID, "second-id", project.RootRefsFrom(p), ""), WorkersConfig{}))
	id, err := queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue", err)
	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: p.ID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	running, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	running.ClaimToken = next.ClaimToken
	for _, rootID := range []string{"first-id", "second-id"} {
		dir, err := projectroot.BranchDirForID(rootID)
		testutil.FailErr(t, "branch folder", err)
		testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(running.WorkspaceRoot, dir, "notes.txt"), []byte("new "+rootID), 0o644))
	}
	if won, err := queue.Complete(ctx, running, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}

	service := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: services.Promotions, DataDir: dataDir, Projects: projects}
	chatFolders := func(ctx context.Context, _ string) ([]projectroot.RootRef, error) {
		p, err := projects.Get(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		return project.RootRefsFrom(p), nil
	}
	service.SessionRoots = chatFolders
	stored, _ := queue.reads.Get(id)
	own := "notes.txt"
	other := projectroot.DisplayPath(service.taskRootRefs(ctx, stored), "second-id", "first-id", "notes.txt")
	preview, err := service.PreviewForSession(ctx, "parent", id, "", nil)
	testutil.FailErr(t, "preview", err)
	if paths := slices.Sorted(slices.Values(preview.ChangedPaths)); !slices.Equal(paths, slices.Sorted(slices.Values([]string{own, other}))) || other == own {
		t.Fatalf("changed paths = %q, want %q and %q", paths, own, other)
	}

	moved := filepath.Join(base, "moved")
	testutil.FailErr(t, "move folder", os.Rename(second, moved))
	attach := func(dir string) {
		_, err := database.ExecContext(ctx, `UPDATE project_roots SET path = ? WHERE id = 'second-id'`, dir)
		testutil.FailErr(t, "attach folder", err)
	}
	attach(moved)
	_, err = service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the old place was made again: %v", err)
	}
	testutil.FailErr(t, "another folder at the old place", os.Mkdir(second, 0o755))
	worktree := t.TempDir()
	for name, tc := range map[string]struct {
		folders func(context.Context, string) ([]projectroot.RootRef, error)
		place   string
	}{
		"moved": {chatFolders, moved},
		"detached": {func(ctx context.Context, chat string) ([]projectroot.RootRef, error) {
			roots, err := chatFolders(ctx, chat)
			return slices.DeleteFunc(roots, func(r projectroot.RootRef) bool { return r.ID == "second-id" }), err
		}, ""},
		"chat in a worktree": {func(ctx context.Context, chat string) ([]projectroot.RootRef, error) {
			roots, err := chatFolders(ctx, chat)
			for i := range roots {
				if roots[i].ID == "second-id" {
					roots[i].Path = worktree
				}
			}
			return roots, err
		}, worktree},
	} {
		service.SessionRoots = tc.folders
		_, err = service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
		rejected := overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetMismatch.String())
		if rejected.Data["requested_path"] != tc.place {
			t.Fatalf("%s: refusal = %+v, want the folder's place %q", name, rejected.Data, tc.place)
		}
		if entries, err := os.ReadDir(second); err != nil || len(entries) != 0 {
			t.Fatalf("%s: the old place holds %v, %v", name, entries, err)
		}
	}
	service.SessionRoots = chatFolders
	assertFileHolds(t, filepath.Join(first, "notes.txt"), "first-id")

	testutil.FailErr(t, "clear the old place", os.Remove(second))
	testutil.FailErr(t, "move back", os.Rename(moved, second))
	attach(second)
	result, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("landing = %+v", result)
	}
	assertFileHolds(t, filepath.Join(first, "notes.txt"), "new first-id")
	assertFileHolds(t, filepath.Join(second, "notes.txt"), "new second-id")
}

// A write into a project folder that is gone does not make the folder again.
func TestALandedWriteDoesNotMakeItsProjectFolder(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	task := &api.WorkerTask{WorkspacePath: gone, WorkspaceRootID: "root", WorkerFolders: api.WorkerFolders{WorkspaceRoot: t.TempDir()}}
	promote := PromoteRootsForTask(task, []projectroot.RootRef{{ID: "root", Path: gone, IsPrimary: true}})
	if err := promote.writePrimaryBytes(task, "src/new.go", []byte("new"), nil, nil); err == nil {
		t.Fatal("wrote into a folder that is gone")
	}
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the folder was made again: %v", err)
	}
}
