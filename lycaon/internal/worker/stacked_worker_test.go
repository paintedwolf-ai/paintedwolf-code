package worker_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/resultlanding"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *LayeredWorkerFixture) enqueueStacked(t *testing.T, baseID string) (string, error) {
	t.Helper()
	id, err := f.Queue.Enqueue(t.Context(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.Source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go", "child.go"}, BaseOverlayID: baseID},
		AgentType: "implementer", Prompt: "Extend main.go", Brief: "Extend main.go",
	})
	testutil.FailErr(t, "enqueue stacked", err)
	if _, err := f.Queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); err != nil {
		return id, err
	}
	return id, nil
}

func (f *LayeredWorkerFixture) CompleteWithChange(t *testing.T, task *api.WorkerTask, write func()) *api.WorkerTask {
	t.Helper()
	write()
	if won, err := f.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	completed, ok := f.Queue.reads.Get(task.ID)
	if !ok || completed.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("completed worker is not pending: %+v", completed)
	}
	return completed
}

func (f *LayeredWorkerFixture) ClaimChild(t *testing.T, baseID string) *api.WorkerTask {
	t.Helper()
	id, err := f.enqueueStacked(t, baseID)
	testutil.FailErr(t, "claim next stacked", err)
	child, err := f.Queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim stacked branch", err)
	next, ok := f.Queue.reads.Get(id)
	if !ok {
		t.Fatal("stacked job not found")
	}
	child.ClaimToken = next.ClaimToken
	return child
}

// stackedPromotionHook crashes a promotion after its effects and before its commit.
type stackedPromotionHook struct{ crash bool }

func (h *stackedPromotionHook) PrepareOverlayPromotion(context.Context, api.WorkerTask, []string, []string) (obligation.Plan, error) {
	if h.crash {
		panic(testutil.ErrCrash)
	}
	return obligation.Plan{}, nil
}

func (*stackedPromotionHook) PublishObligation(context.Context, obligation.Plan) error { return nil }

func testStackedWorkerPromotion(t *testing.T, selector *adapter.Selector, write func(*testing.T, *api.WorkerTask, string, string)) {
	fixture := worker.NewLayeredWorkerFixture(t, selector)
	// Worker storage sits under the engine's state root, as it does in production.
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(fixture.Branches))
	parent := fixture.Claim(t)
	if snap, _, ok := workspace.BranchWorkspaceState(parent.WorkspaceRoot); !ok || snap.Adapter.PreparationKind != adapter.PreparationMounted {
		t.Fatalf("the parent worker did not get a mounted view: %+v", snap.Adapter)
	}
	t.Cleanup(func() {
		_ = fixture.Manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: parent.ID, Root: parent.WorkspaceRoot})
	})
	completed := fixture.CompleteWithChange(t, parent, func() { write(t, parent, "main.go", "package parent\n") })
	_, parentManifest, published, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open parent checkpoint", err)
	if !published {
		t.Fatal("parent published no checkpoint")
	}
	// The parent keeps its live view; a later edit must not reach the child.
	write(t, parent, "main.go", "package later\n")

	child := fixture.ClaimChild(t, parent.ID)
	t.Cleanup(func() {
		_ = fixture.Manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: child.ID, Root: child.WorkspaceRoot})
	})
	view := worker.RequireMountedView(t, fixture.Views, child.WorkspaceRoot)
	seen, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: view.PrimaryRootID, Rel: "main.go"})
	testutil.FailErr(t, "read through child view", err)
	if string(seen) != "package parent\n" {
		t.Fatalf("child view holds %q, not its parent's checkpoint", seen)
	}
	worker.AssertFileHolds(t, filepath.Join(fixture.Source, "main.go"), "package main\n")

	childDone := fixture.CompleteWithChange(t, child, func() { write(t, child, "child.go", "package child\n") })
	_, childManifest, published, err := session.OpenTaskCheckpointStore(childDone, "")
	testutil.FailErr(t, "open child checkpoint", err)
	if !published || len(childManifest.ParentCheckpoints) == 0 || childManifest.ParentCheckpoints[0] != parentManifest.CheckpointID {
		t.Fatalf("child checkpoint parents = %v, want %s", childManifest.ParentCheckpoints, parentManifest.CheckpointID)
	}

	hook := &stackedPromotionHook{}
	dataDir := t.TempDir()
	svc := &resultlanding.MergeService{Queue: fixture.Queue.Reads(), Branches: fixture.Queue.Branches, Store: fixture.Promotions, DataDir: dataDir, Workspace: fixture.Manager, Scans: hook}
	coordinator, err := fixture.Manager.CheckpointCoordinator()
	testutil.FailErr(t, "coordinator", err)
	assertOriginalTarget := func(t *testing.T) {
		t.Helper()
		worker.AssertFileHolds(t, filepath.Join(fixture.Source, "main.go"), "package main\n")
		if _, err := os.Lstat(filepath.Join(fixture.Source, "child.go")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed promotion left child.go: %v", err)
		}
		if task, ok := fixture.Queue.Reads().Get(parent.ID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("failed promotion settled the parent: %+v", task)
		}
	}

	// A failed commit restores the target before PromoteOverlay returns.
	_, err = fixture.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_stacked_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	testutil.FailErr(t, "install commit fault", err)
	if _, err := svc.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{}); err == nil {
		t.Fatal("promotion ignored its commit failure")
	}
	assertOriginalTarget(t)
	if task, ok := fixture.Queue.Reads().Get(child.ID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed promotion left status %+v", task)
	}
	_, err = fixture.DB.ExecContext(t.Context(), `DROP TRIGGER reject_stacked_completion`)
	testutil.FailErr(t, "remove commit fault", err)

	// A crash after every effect leaves a record that startup rolls back; nothing waits on a retry.
	hook.crash = true
	testutil.CrashDuring(t, func() { _, _ = svc.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{}) })
	worker.AssertFileHolds(t, filepath.Join(fixture.Source, "child.go"), "package child\n")
	hook.crash = false
	_, err = fixture.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, child.ID)
	testutil.FailErr(t, "expire crashed lease", err)
	restarted := &resultlanding.MergeService{Queue: fixture.Queue.Reads(), Branches: fixture.Queue.Branches, Store: fixture.Promotions, DataDir: dataDir, Workspace: fixture.Manager, Scans: hook}
	testutil.FailErr(t, "startup recovery", restarted.RecoverOrphanedMergeApplies(t.Context()))
	assertOriginalTarget(t)

	result, err := restarted.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote after recovery", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %s", result.Status)
	}
	worker.AssertFileHolds(t, filepath.Join(fixture.Source, "main.go"), "package parent\n")
	worker.AssertFileHolds(t, filepath.Join(fixture.Source, "child.go"), "package child\n")
	if task, ok := fixture.Queue.Reads().Get(parent.ID); !ok || task.MergeStatus != api.WorkerMergeStatusMerged {
		t.Fatalf("the landing left the parent it carried: %+v", task)
	}
	claims, err := coordinator.ListClaims()
	testutil.FailErr(t, "claims", err)
	for _, claim := range claims {
		if claim.Kind == recovery.ClaimPromotion {
			t.Fatalf("settled promotion kept its claim: %+v", claim)
		}
	}
}

func TestStackedWorkerClaimsAndPromotesThroughTheOneTransaction(t *testing.T) {
	t.Run("fixture view", func(t *testing.T) {
		selector := worker.FixtureMountedSelector()
		testStackedWorkerPromotion(t, selector, func(t *testing.T, task *api.WorkerTask, rel, content string) {
			worker.WriteThroughClaimedView(t, selector.Registry, task, rel, content)
		})
	})
	t.Run("real mount", func(t *testing.T) {
		selector := workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		worker.SkipWithoutMount(t, selector)
		testStackedWorkerPromotion(t, selector, func(t *testing.T, task *api.WorkerTask, rel, content string) {
			testutil.FailErr(t, "write through the mount", os.WriteFile(filepath.Join(task.WorkspaceRoot, rel), []byte(content), 0o644))
		})
	})
}
