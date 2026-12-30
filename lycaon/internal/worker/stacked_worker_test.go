package worker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *layeredWorkerFixture) enqueueStacked(t *testing.T, baseID string) (string, error) {
	t.Helper()
	ctx := t.Context()
	id, err := f.queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go", "child.go"}, BaseOverlayID: baseID},
		AgentType: "implementer", Prompt: "Extend main.go", Brief: "Extend main.go",
	})
	testutil.FailErr(t, "enqueue stacked", err)
	if baseID != "" {
		baseTask, hasBase := f.queue.reads.Get(baseID)
		if hasBase && baseTask != nil && baseTask.Status == api.WorkerStatusComplete {
			records := workerrecords.New(f.db)
			cp, err := f.manager.CheckpointCoordinator()
			testutil.FailErr(t, "checkpoint coordinator", err)
			f.queue.Branches.SetWorkerLanes(&WorkerLanes{
				Records:     records,
				Lanes:       workerlane.New(f.manager, records),
				Checkpoints: cp,
				State:       workerlane.NewM14State(f.queue.reads),
			})
			if f.db != nil {
				testdbseed.InsertSession(t, f.db, "stacked-coord", testdbseed.DefaultProjectID)
				_, _ = f.db.ExecContext(ctx, `UPDATE worker_jobs SET parent_session_id = 'stacked-coord' WHERE id IN (?, ?) AND COALESCE(parent_session_id, '') = ''`, baseID, id)
			}
			actor := workerrecords.Actor{SessionID: "stacked-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "stacked-coord"}
			baseHandle := "res-" + baseID
			var existingRes string
			if err := f.db.QueryRowContext(ctx, `SELECT id FROM worker_results WHERE worker_job_id = ?`, baseID).Scan(&existingRes); err == nil && existingRes != "" {
				baseHandle = existingRes
			}
			if names, ok, _ := records.NamesByJob(ctx, baseID); ok && names.Handle != "" {
				baseHandle = names.Handle
			} else {
				bw, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "base-w-" + baseID}, workerrecords.WorkerSpec{
					AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
				})
				testutil.FailErr(t, "create base worker", err)
				_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "base-r-" + baseID}, bw.WorkerID, workerrecords.RoundSpec{
					JobID: baseID, ExecutionTarget: "local",
				})
				testutil.FailErr(t, "admit base round", err)
				_, cpID, _ := workspace.BranchCheckpoint(baseTask.WorkspaceRoot)
				now := timelayout.Format(time.Now().UTC())
				if existingRes == "" {
					_, err = f.db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, baseHandle, baseID, now)
					testutil.FailErr(t, "insert base result", err)
				}
				_, err = db.New(f.db).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
					SettledAt: db.NullString(now), CheckpointID: cpID, JobID: baseID,
				})
				testutil.FailErr(t, "settle base round", err)
			}
			cw, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "child-w-" + id}, workerrecords.WorkerSpec{
				AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: baseHandle,
			})
			testutil.FailErr(t, "create child worker", err)
			_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "child-r-" + id}, cw.WorkerID, workerrecords.RoundSpec{
				JobID: id, ExecutionTarget: "local", BaseResultID: baseHandle,
			})
			testutil.FailErr(t, "admit child round", err)
		}
	}
	if _, err := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); err != nil {
		return id, err
	}
	return id, nil
}

func (f *layeredWorkerFixture) completeWithChange(t *testing.T, task *api.WorkerTask, write func()) *api.WorkerTask {
	t.Helper()
	write()
	if won, err := f.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	completed, ok := f.queue.reads.Get(task.ID)
	if !ok || completed.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("completed worker is not pending: %+v", completed)
	}
	return completed
}

func (f *layeredWorkerFixture) claimChild(t *testing.T, baseID string) *api.WorkerTask {
	t.Helper()
	id, err := f.enqueueStacked(t, baseID)
	testutil.FailErr(t, "claim next stacked", err)
	child, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim stacked branch", err)
	if f.db != nil {
		_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = NULL WHERE id IN (?, ?) AND parent_session_id = 'stacked-coord'`, baseID, id)
		testutil.FailErr(t, "restore parent_session_id", err)
	}
	next, ok := f.queue.reads.Get(id)
	if !ok {
		t.Fatal("stacked job not found")
	}
	child.ClaimToken = next.ClaimToken
	child.ParentSessionID = next.ParentSessionID
	return child
}

func assertFileHolds(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+filepath.Base(path), err)
	if string(raw) != want {
		t.Fatalf("%s = %q, want %q", filepath.Base(path), raw, want)
	}
}

// A materialized parent's published checkpoint is immutable even if its live tree changes.
func TestMaterializedStackedWorkerStartsFromItsParentsSealedResult(t *testing.T) {
	fixture := newLayeredWorkerFixture(t, nil)
	parent := fixture.claim(t)
	snap, ok := workspace.BranchWorkspaceState(parent.WorkspaceRoot)
	if !ok || snap.Adapter.PreparationKind != adapter.PreparationMaterialized {
		t.Fatalf("expected a materialized parent: %+v", snap)
	}
	completed := fixture.completeWithChange(t, parent, func() {
		testutil.FailErr(t, "edit parent", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "main.go"), []byte("package parent\n"), 0o644))
		testutil.FailErr(t, "remove in parent", os.Remove(filepath.Join(parent.WorkspaceRoot, "gone.go")))
	})
	_, parentManifest, published, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
	testutil.FailErr(t, "open parent checkpoint", err)
	if !published || parentManifest.WorkerID != parent.ID {
		t.Fatal("parent published no checkpoint")
	}
	// Nothing may read this: a later edit of the parent's tree must not reach the child.
	testutil.FailErr(t, "edit parent after seal", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "main.go"), []byte("package later\n"), 0o644))

	child := fixture.claimChild(t, parent.ID)
	start, err := workspace.RoundStart(t.Context(), child.WorkspaceStateRoot, child.WorkspaceRoot)
	testutil.FailErr(t, "bind child", err)
	changes, err := workspace.InspectBranch(t.Context(), child.WorkspaceRoot, workspace.SettleBranch, workspace.BranchEvidence{StateRoot: child.WorkspaceStateRoot, StartCheckpointID: start})
	if err != nil || len(changes.Paths()) != 0 {
		t.Fatalf("counted the parent as child work: %v, %v", changes.Paths(), err)
	}
	assertFileHolds(t, filepath.Join(child.WorkspaceRoot, "main.go"), "package parent\n")
	if _, err := os.Lstat(filepath.Join(child.WorkspaceRoot, "gone.go")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("parent's deletion did not reach the child: %v", err)
	}
	assertFileHolds(t, filepath.Join(fixture.source, "main.go"), "package main\n")
	coordinator, err := fixture.manager.CheckpointCoordinator()
	testutil.FailErr(t, "coordinator", err)
	claims, err := coordinator.ListClaims()
	testutil.FailErr(t, "claims", err)
	childRound, hasChildRound, err := workerrecords.New(fixture.db).RoundByJob(t.Context(), child.ID)
	testutil.FailErr(t, "lookup child round", err)
	childViewID := filepath.Base(child.WorkspaceRoot)
	isChildHolder := func(workerID string) bool {
		return workerID == child.ID || workerID == childViewID || (hasChildRound && workerID == childRound.WorkerID)
	}
	pinned := false
	for _, claim := range claims {
		pinned = pinned || (claim.Kind == recovery.ClaimStackedChild && isChildHolder(claim.WorkerID))
	}
	if !pinned {
		t.Fatalf("child holds no retention on its parent: %+v", claims)
	}
	unchanged := child
	poller := NewLocalWorkerPoller(fixture.queue, fixture.queue.reads, completeExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	poller.execute(t.Context(), unchanged)
	if hasChildRound {
		now := timelayout.Format(time.Now().UTC())
		_, err := db.New(fixture.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), CheckpointID: "", JobID: unchanged.ID,
		})
		testutil.FailErr(t, "settle unchanged child round", err)
		actor := workerrecords.Actor{SessionID: "stacked-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "stacked-coord"}
		_, err = workerrecords.New(fixture.db).Close(t.Context(), actor, workerrecords.Op{ID: "close-" + unchanged.ID}, childRound.WorkerID, "unchanged")
		testutil.FailErr(t, "close unchanged child worker", err)
		_, err = fixture.queue.Branches.ReleaseDisposedBranches(t.Context())
		testutil.FailErr(t, "release unchanged child lane", err)
	}
	got, ok, err := fixture.queue.reads.ReadTask(t.Context(), unchanged.ID)
	if err != nil || !ok || got.Status != api.WorkerStatusComplete || (!hasChildRound && got.WorkspaceRoot != "") {
		t.Fatalf("unchanged child: found=%v err=%v job=%+v", ok, err, got)
	}
	if _, err := os.Lstat(unchanged.WorkspaceRoot); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unchanged child folder remained: %v", err)
	}
	claims, err = coordinator.ListClaims()
	testutil.FailErr(t, "released claims", err)
	for _, claim := range claims {
		if claim.Kind == recovery.ClaimStackedChild && isChildHolder(claim.WorkerID) {
			t.Fatalf("unchanged child kept its parent claim: %+v", claim)
		}
	}

	child = fixture.claimChild(t, parent.ID)
	childCompleted := fixture.completeWithChange(t, child, func() {
		testutil.FailErr(t, "edit child", os.WriteFile(filepath.Join(child.WorkspaceRoot, "main.go"), []byte("package child\n"), 0o644))
	})
	store, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), childCompleted, "")
	testutil.FailErr(t, "open child checkpoint", err)
	if !published {
		t.Fatal("child published no checkpoint")
	}
	foundBase := false
	for _, entry := range manifest.Entries {
		if entry.Path.Rel != "main.go" {
			continue
		}
		body, err := store.ReadBlob(entry.Base.SHA256)
		testutil.FailErr(t, "read child's retained merge base", err)
		if string(body) != "package parent\n" || entry.Base.Layer != layeredfs.LayerParent {
			t.Fatalf("child merge base = %q layer=%s", body, entry.Base.Layer)
		}
		foundBase = true
	}
	if !foundBase {
		t.Fatal("child checkpoint lost changed main.go")
	}
	if err := fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: child.ID, Root: child.WorkspaceRoot}); !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("destroy published child: %v", err)
	}
	assertFileHolds(t, filepath.Join(child.WorkspaceRoot, "main.go"), "package child\n")
	claims, err = coordinator.ListClaims()
	testutil.FailErr(t, "claims after refused release", err)
	secondViewID := filepath.Base(child.WorkspaceRoot)
	for _, claim := range claims {
		if claim.Kind == recovery.ClaimStackedChild && (claim.WorkerID == child.ID || claim.WorkerID == secondViewID) {
			return
		}
	}
	t.Fatal("retained child lost its parent")
}

// Each sealed result is a delta over its own parent, so a grandchild sees the whole chain.
func TestMaterializedStackedChainReachesAGrandchild(t *testing.T) {
	fixture := newLayeredWorkerFixture(t, nil)
	parent := fixture.claim(t)
	fixture.completeWithChange(t, parent, func() {
		testutil.FailErr(t, "edit parent", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "main.go"), []byte("package parent\n"), 0o644))
	})
	child := fixture.claimChild(t, parent.ID)
	fixture.completeWithChange(t, child, func() {
		testutil.FailErr(t, "add in child", os.WriteFile(filepath.Join(child.WorkspaceRoot, "child.go"), []byte("package child\n"), 0o644))
	})
	root, ctx := child.WorkspaceRoot, t.Context()
	if err := fixture.manager.EvictWorkerBranch(ctx, root, nil); !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("evict published child: %v", err)
	}
	assertFileHolds(t, filepath.Join(root, "main.go"), "package parent\n")
	assertFileHolds(t, filepath.Join(root, "child.go"), "package child\n")
	grandchild := fixture.claimChild(t, child.ID)
	assertFileHolds(t, filepath.Join(grandchild.WorkspaceRoot, "main.go"), "package parent\n")
	assertFileHolds(t, filepath.Join(grandchild.WorkspaceRoot, "child.go"), "package child\n")
}

func TestStackedWorkerRefusesAParentWithNoImmutableResult(t *testing.T) {
	fixture := newLayeredWorkerFixture(t, nil)
	running := fixture.claim(t)
	id, err := fixture.enqueueStacked(t, running.ID)
	testutil.FailErr(t, "claim next", err)
	if _, err := fixture.queue.Branches.ClaimWorkerBranch(t.Context(), id); !errors.Is(err, ErrWorkerBranchClaimFailed) {
		t.Fatalf("claim over a running parent = %v", err)
	}
	if task, ok := fixture.queue.reads.Get(id); !ok || task.WorkspaceRoot != "" {
		t.Fatalf("refused claim left a branch: %+v", task)
	}
}

// stackedPromotionHook crashes a promotion after its effects and before its commit.
type stackedPromotionHook struct{ crash bool }

func (h *stackedPromotionHook) PrepareOverlayPromotion(context.Context, api.WorkerTask, []string, []string) (obligation.Plan, error) {
	if h.crash {
		panic(errPromoteCrash)
	}
	return obligation.Plan{}, nil
}

func (*stackedPromotionHook) PublishObligation(context.Context, obligation.Plan) error { return nil }

func testStackedWorkerPromotion(t *testing.T, selector *adapter.Selector, write func(*testing.T, *api.WorkerTask, string, string)) {
	fixture := newLayeredWorkerFixture(t, selector)
	// Worker storage sits under the engine's state root, as it does in production.
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(fixture.branches))
	parent := fixture.claim(t)
	if snap, ok := workspace.BranchWorkspaceState(parent.WorkspaceRoot); !ok || snap.Adapter.PreparationKind != adapter.PreparationMounted {
		t.Fatalf("the parent worker did not get a mounted view: %+v", snap.Adapter)
	}
	t.Cleanup(func() {
		testutil.FailErr(t, "settle parent", fixture.manager.SettleBranchRuntime(context.WithoutCancel(t.Context()), parent.WorkspaceRoot, nil))
	})
	completed := fixture.completeWithChange(t, parent, func() { write(t, parent, "main.go", "package parent\n") })
	_, parentManifest, published, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
	testutil.FailErr(t, "open parent checkpoint", err)
	if !published {
		t.Fatal("parent published no checkpoint")
	}
	// The parent keeps its live view; a later edit must not reach the child.
	write(t, parent, "main.go", "package later\n")

	child := fixture.claimChild(t, parent.ID)
	t.Cleanup(func() {
		testutil.FailErr(t, "settle child", fixture.manager.SettleBranchRuntime(context.WithoutCancel(t.Context()), child.WorkspaceRoot, nil))
	})
	view := requireMountedView(t, fixture.selector, child.WorkspaceRoot)
	seen, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: view.PrimaryRootID, Rel: "main.go"})
	testutil.FailErr(t, "read through child view", err)
	if string(seen) != "package parent\n" {
		t.Fatalf("child view holds %q, not its parent's checkpoint", seen)
	}
	assertFileHolds(t, filepath.Join(fixture.source, "main.go"), "package main\n")

	childDone := fixture.completeWithChange(t, child, func() { write(t, child, "child.go", "package child\n") })
	_, childManifest, published, err := session.OpenTaskCheckpointStore(t.Context(), childDone, "")
	testutil.FailErr(t, "open child checkpoint", err)
	if !published || len(childManifest.ParentCheckpoints) == 0 || childManifest.ParentCheckpoints[0] != parentManifest.CheckpointID {
		t.Fatalf("child checkpoint parents = %v, want %s", childManifest.ParentCheckpoints, parentManifest.CheckpointID)
	}

	hook := &stackedPromotionHook{}
	dataDir := t.TempDir()
	svc := &MergeService{Queue: fixture.queue.reads, Branches: fixture.queue.Branches, Store: fixture.promotions, Lanes: &WorkerLanes{Records: workerrecords.New(fixture.db)}, DataDir: dataDir, Workspace: fixture.manager, Scans: hook}
	coordinator, err := fixture.manager.CheckpointCoordinator()
	testutil.FailErr(t, "coordinator", err)
	assertOriginalTarget := func(t *testing.T) {
		t.Helper()
		assertFileHolds(t, filepath.Join(fixture.source, "main.go"), "package main\n")
		if _, err := os.Lstat(filepath.Join(fixture.source, "child.go")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed promotion left child.go: %v", err)
		}
		for _, id := range []string{parentManifest.CheckpointID, childManifest.CheckpointID} {
			if _, landed, err := coordinator.LoadLandingReceipt(id); err != nil || landed {
				t.Fatalf("failed promotion left a landing for %s: landed=%v err=%v", id, landed, err)
			}
		}
	}

	// A failed commit restores the target before PromoteOverlay returns.
	_, err = fixture.db.ExecContext(t.Context(), `CREATE TRIGGER reject_stacked_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	testutil.FailErr(t, "install commit fault", err)
	if _, err := svc.PromoteOverlay(t.Context(), child.ParentSessionID, child.ID, api.PromoteOverlayInput{}); err == nil {
		t.Fatal("promotion ignored its commit failure")
	}
	assertOriginalTarget(t)
	if task, ok := fixture.queue.reads.Get(child.ID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed promotion left status %+v", task)
	}
	_, err = fixture.db.ExecContext(t.Context(), `DROP TRIGGER reject_stacked_completion`)
	testutil.FailErr(t, "remove commit fault", err)

	// A crash after every effect leaves a record that startup rolls back; nothing waits on a retry.
	hook.crash = true
	crashDuring(t, func() {
		_, _ = svc.PromoteOverlay(t.Context(), child.ParentSessionID, child.ID, api.PromoteOverlayInput{})
	})
	assertFileHolds(t, filepath.Join(fixture.source, "child.go"), "package child\n")
	hook.crash = false
	_, err = fixture.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, child.ID)
	testutil.FailErr(t, "expire crashed lease", err)
	restarted := &MergeService{Queue: fixture.queue.reads, Branches: fixture.queue.Branches, Store: fixture.promotions, Lanes: &WorkerLanes{Records: workerrecords.New(fixture.db)}, DataDir: dataDir, Workspace: fixture.manager, Scans: hook}
	testutil.FailErr(t, "startup recovery", restarted.RecoverOrphanedMergeApplies(t.Context()))
	assertOriginalTarget(t)

	result, err := restarted.PromoteOverlay(t.Context(), child.ParentSessionID, child.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote after recovery", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %s", result.Status)
	}
	assertFileHolds(t, filepath.Join(fixture.source, "main.go"), "package parent\n")
	assertFileHolds(t, filepath.Join(fixture.source, "child.go"), "package child\n")
	for _, id := range []string{parentManifest.CheckpointID, childManifest.CheckpointID} {
		if _, landed, err := coordinator.LoadLandingReceipt(id); err != nil || !landed {
			t.Fatalf("no landing for %s: landed=%v err=%v", id, landed, err)
		}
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
		selector := fixtureMountedSelector()
		testStackedWorkerPromotion(t, selector, func(t *testing.T, task *api.WorkerTask, rel, content string) {
			writeThroughClaimedView(t, selector, task, rel, content)
		})
	})
	t.Run("real mount", func(t *testing.T) {
		selector := workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		adaptertest.RequireMount(t, selector)
		testStackedWorkerPromotion(t, selector, func(t *testing.T, task *api.WorkerTask, rel, content string) {
			testutil.FailErr(t, "write through the mount", os.WriteFile(filepath.Join(task.WorkspaceRoot, rel), []byte(content), 0o644))
		})
	})
}

// A worker's commit in a non-primary root reaches that root's repository at promotion, and rollback
// takes it back out. Real mounts: this is the path a worker's own Git takes.
func TestNonPrimaryRootRefsReachPromotionAndRollBack(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	roots := make([]projectroot.RootRef, 0, 2)
	for _, id := range []string{"p", "s"} {
		source := filepath.Join(t.TempDir(), "source-"+id)
		testutil.FailErr(t, "mkdir source", os.MkdirAll(source, 0o755))
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "file.txt"), []byte(id+"\n"), 0o644))
		gittest.InitCommit(t, source, "initial "+id)
		roots = append(roots, projectroot.RootRef{ID: id, Label: id, Path: source, IsPrimary: id == "p"})
	}
	// Worker storage sits under the engine's state root, as it does in production.
	t.Setenv("LYCAON_CONFIG_DIR", base)
	branches := enginepaths.WorkerBranchesRootUnder(base)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	selector := workspace.HostSelector()
	selector.BudgetFor = adaptertest.ZeroBudget
	adaptertest.RequireMount(t, selector)
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{}).WithPrivateGit(privateGit)
	_, err = manager.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "discover worker views before claiming", err)
	binding, _, err := manager.CreateWorkerBranch(workspace.WithWorkspaceProject(t.Context(), testdbseed.DefaultProjectID), roots, "p", "job-roots")
	testutil.FailErr(t, "create branch", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "settle worker", manager.SettleBranchRuntime(context.WithoutCancel(t.Context()), binding.Root, nil))
	})
	if binding.Selection.Facts.PreparationKind != adapter.PreparationMounted {
		t.Fatalf("a host that mounts did not mount this worker: %+v", binding.Selection.Facts)
	}
	dir, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "branch dir", err)
	secondary := filepath.Join(binding.Root, dir)
	worktree, finish, managed, err := privategit.PrepareManagerViewOperation(t.Context(), privateGit, secondary, binding.ID)
	testutil.FailErr(t, "prepare secondary Git", err)
	if !managed {
		t.Fatal("secondary root is not a managed view")
	}
	testutil.FailErr(t, "finish prepare", finish())
	testutil.FailErr(t, "write in secondary", os.WriteFile(filepath.Join(worktree, "added.txt"), []byte("added\n"), 0o644))
	gitExec := privategit.NewGitExecutor(privateGit, privategit.SecondaryViewID(binding.ID, "s"))
	_, err = gitExec.Run(t.Context(), ".", "add", "added.txt")
	testutil.FailErr(t, "add", err)
	_, err = gitExec.Run(t.Context(), ".", "commit", "-m", "worker commit")
	testutil.FailErr(t, "commit", err)
	out, err := gitExec.Run(t.Context(), ".", "rev-parse", "HEAD")
	testutil.FailErr(t, "rev-parse", err)
	commit := strings.TrimSpace(out)
	gitDir := filepath.Join(roots[1].Path, ".git")
	if _, statErr := os.Stat(filepath.Join(gitDir, "objects", commit[:2], commit[2:])); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("private commit reached the source repository early: %v", statErr)
	}

	publishedID, err := workspace.PublishBranchCheckpoint(t.Context(), base, binding.Root)
	testutil.FailErr(t, "publish", err)
	if publishedID == "" {
		t.Fatal("mounted branch was not published")
	}
	task := &api.WorkerTask{ID: binding.ID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: roots[0].Path, WorkerFolders: api.WorkerFolders{WorkspaceStateRoot: binding.StateRoot, WorkspaceRoot: binding.Root}}
	_, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !published {
		t.Fatal("no checkpoint published")
	}
	found := false
	for _, oid := range manifest.PrivateGit.Roots["s"].Refs {
		found = found || oid == commit
	}
	if !found {
		t.Fatalf("manifest omits the secondary root's commit %s: %+v", commit, manifest.PrivateGit.Roots)
	}

	_, _, promoter, ok, err := session.NewTaskCheckpointPromoter(t.Context(), task, roots, "")
	testutil.FailErr(t, "new promoter", err)
	if !ok {
		t.Fatal("promoter not created")
	}
	preview, err := promoter.Preview(t.Context(), checkpoint.PreviewRequest{
		CheckpointID: manifest.CheckpointID, ExpectedWorkerID: manifest.WorkerID, ExpectedProjectID: task.ProjectID,
	})
	testutil.FailErr(t, "preview", err)
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(base, "tx"), ID: "roots"})
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply", session.ApplyTaskCheckpoint(t.Context(), txn, task, roots, preview))
	imported := gittest.Run(t, roots[1].Path, "for-each-ref", "--format=%(objectname)", "refs/lycaon/workers/"+binding.ID)
	if !strings.Contains(imported, commit) {
		t.Fatalf("secondary ref not imported: %q", imported)
	}
	if head := gittest.Run(t, roots[1].Path, "rev-parse", "HEAD"); head == commit {
		t.Fatal("import moved the source repository's HEAD")
	}
	testutil.FailErr(t, "rollback", txn.Rollback(t.Context()))
	if refs := gittest.Run(t, roots[1].Path, "for-each-ref", "refs/lycaon"); refs != "" {
		t.Fatalf("rollback left refs in the secondary root: %q", refs)
	}
}
func TestRefusedLandingKeepsEarlierFileAcrossRestrictedFolder(t *testing.T) {
	src := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(src, "a"), []byte("original"), 0644))
	testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(src, "z"), 0755))
	f := layeredWorkerAt(t, fixtureMountedSelector(), src, workspace.Filesystem{})
	task := f.claim(t)
	v := requireMountedView(t, f.selector, task.WorkspaceRoot)
	q := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: v.PrimaryRootID, Rel: rel}
	}
	f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "remove earlier file", v.Core.Unlink(q("a"), false))
		writeThroughClaimedView(t, f.selector, task, "z/child", "new")
		mode := os.FileMode(0644)
		_, err := v.Core.SetAttr(q("z"), layeredfs.SetAttrRequest{Mode: &mode})
		testutil.FailErr(t, "restrict folder", err)
	})
	_, err := f.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_landing BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status = 'merged' BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`)
	testutil.FailErr(t, "refuse commit", err)
	_, err = newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	if err == nil {
		t.Fatal("unexpected commit")
	}
	t.Logf("refusal: %v", err)
	assertFileHolds(t, filepath.Join(src, "a"), "original")
	info, err := os.Stat(filepath.Join(src, "z"))
	testutil.FailErr(t, "folder", err)
	if info.Mode().Perm() != 0755 {
		t.Fatalf("folder mode %v", info.Mode())
	}
	if _, err := os.Lstat(filepath.Join(src, "z", "child")); !os.IsNotExist(err) {
		t.Fatalf("child: %v", err)
	}
}

func TestClosedParentFolderRollsBackWhenChildCannotBeRead(t *testing.T) {
	f, task, w := claimReportFolder(t, "mounted")
	f.completeWithChange(t, task, func() {
		w.write("main.go")
		w.write("before/child")
		_, err := w.view.Core.SetAttr(w.path("before"), layeredfs.SetAttrRequest{Mode: new(os.FileMode(0400))})
		testutil.FailErr(t, "close parent folder", err)
	})
	child := f.claimChild(t, task.ID)
	view := requireMountedView(t, f.selector, child.WorkspaceRoot)
	f.completeWithChange(t, child, func() {
		cw := workerFolder{t: t, root: child.WorkspaceRoot, view: view}
		_, err := view.Core.SetAttr(cw.path("before"), layeredfs.SetAttrRequest{Mode: new(os.FileMode(0755))})
		testutil.FailErr(t, "open child's folder", err)
		cw.writeBytes("before/child", []byte("later"))
	})
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = 'stacked-coord' WHERE id IN (?, ?)`, task.ID, child.ID)
	testutil.FailErr(t, "bind parent session for child rebase", err)
	svc := newMergeServiceForFixture(t, f)
	svc.Sessions = overlayPendingSessionLister{queue: f.queue, ids: []string{child.ID}}
	_, err = svc.PromoteOverlay(t.Context(), "stacked-coord", task.ID, api.PromoteOverlayInput{})
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), child.ID) {
		t.Errorf("expected unreadable child %s, got %v", child.ID, err)
	}
	dir := filepath.Join(f.source, "before")
	info, err := os.Stat(dir)
	testutil.FailErr(t, "stat restored folder", err)
	if info.Mode().Perm() != 0755 {
		t.Fatalf("folder permissions after rollback: %v", info.Mode())
	}
	assertFileHolds(t, filepath.Join(dir, "child"), "original\n")
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	for _, id := range []string{task.ID, child.ID} {
		row, ok := f.queue.reads.Get(id)
		if !ok || row.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("pending result lost: %+v", row)
		}
	}
}

func TestStackedLandingEffectivePlanAndDroppedPaths(t *testing.T) {
	newStackedPair := func(t *testing.T, childEdit func(t *testing.T, child *api.WorkerTask)) (*layeredWorkerFixture, *api.WorkerTask, *api.WorkerTask) {
		t.Helper()
		source := t.TempDir()
		testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(source, "a.txt"), []byte("base a\n"), 0o644))
		testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(source, "b.txt"), []byte("base b\n"), 0o644))
		f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))
		parent := f.claim(t)
		parent = f.completeWithChange(t, parent, func() {
			testutil.FailErr(t, "parent a.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "a.txt"), []byte("parent a\n"), 0o644))
			testutil.FailErr(t, "parent b.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "b.txt"), []byte("parent b\n"), 0o644))
		})
		child := f.claimChild(t, parent.ID)
		child = f.completeWithChange(t, child, func() {
			childEdit(t, child)
		})
		return f, parent, child
	}

	t.Run("parent_lands_dropping_b_then_reloaded_child_lands", func(t *testing.T) {
		f, parent, child := newStackedPair(t, func(t *testing.T, child *api.WorkerTask) {
			testutil.FailErr(t, "child c.txt", os.WriteFile(filepath.Join(child.WorkspaceRoot, "c.txt"), []byte("child c\n"), 0o644))
		})
		svc := newMergeServiceForFixture(t, f)
		out, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote parent dropping b.txt", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("parent status = %q, want merged", out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

		reloaded := newMergeServiceForFixture(t, f)
		preview, err := reloaded.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child after reload", err)
		if slices.Contains(preview.ChangedPaths, "b.txt") || slices.Contains(preview.Paths, "b.txt") {
			t.Fatalf("dropped parent path b.txt reappeared in child preview: changed=%v paths=%v", preview.ChangedPaths, preview.Paths)
		}
		childOut, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child after reload", err)
		if childOut.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child status = %q, want merged", childOut.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
		assertFileHolds(t, filepath.Join(f.source, "c.txt"), "child c\n")
	})

	t.Run("parent_lands_dropping_b_child_edits_b_conflicts_against_parent_final", func(t *testing.T) {
		f, parent, child := newStackedPair(t, func(t *testing.T, child *api.WorkerTask) {
			testutil.FailErr(t, "child b.txt", os.WriteFile(filepath.Join(child.WorkspaceRoot, "b.txt"), []byte("child b\n"), 0o644))
		})
		svc := newMergeServiceForFixture(t, f)
		_, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote parent dropping b.txt", err)

		reloaded := newMergeServiceForFixture(t, f)
		childOut, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(childOut.Conflicts) != 1 || childOut.Conflicts[0].Path != "b.txt" {
			t.Fatalf("expected conflict on b.txt, got %+v", childOut.Conflicts)
		}
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
	})

	t.Run("pending_parent_reviewed_and_resolved_through_child_then_parent_lands_explicitly", func(t *testing.T) {
		f, parent, child := newStackedPair(t, func(t *testing.T, child *api.WorkerTask) {
			testutil.FailErr(t, "child c.txt", os.WriteFile(filepath.Join(child.WorkspaceRoot, "c.txt"), []byte("child c\n"), 0o644))
		})
		// Create a conflict on parent's b.txt while parent's a.txt stays clean.
		testutil.FailErr(t, "project edit b.txt", os.WriteFile(filepath.Join(f.source, "b.txt"), []byte("project b\n"), 0o644))

		svc := newMergeServiceForFixture(t, f)
		preview, err := svc.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child with pending parent", err)
		for _, want := range []string{"a.txt", "b.txt", "c.txt"} {
			if !slices.Contains(preview.ChangedPaths, want) || !slices.Contains(preview.Paths, want) {
				t.Fatalf("preview missing %q: changed=%v paths=%v", want, preview.ChangedPaths, preview.Paths)
			}
		}
		if len(preview.Conflicts) != 1 || preview.Conflicts[0].Path != "b.txt" {
			t.Fatalf("preview conflicts = %+v, want b.txt", preview.Conflicts)
		}

		// Resolve parent's conflicting b.txt by dropping it while landing clean a.txt and c.txt.
		childOut, err := svc.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote child dropping parent b.txt", err)
		if childOut.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child status = %q, want merged", childOut.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "project b\n")
		assertFileHolds(t, filepath.Join(f.source, "c.txt"), "child c\n")

		// A later explicit landing of the parent itself is a fresh request and lands b.txt.
		parentOut, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		testutil.FailErr(t, "explicitly promote parent after child", err)
		if parentOut.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("parent status = %q, want merged", parentOut.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "parent b\n")
	})

	t.Run("parent_drops_b_and_writes_a_then_a_undone_on_trunk_reloaded_child_reapplies_only_a", func(t *testing.T) {
		f, parent, child := newStackedPair(t, func(t *testing.T, child *api.WorkerTask) {
			testutil.FailErr(t, "child c.txt", os.WriteFile(filepath.Join(child.WorkspaceRoot, "c.txt"), []byte("child c\n"), 0o644))
		})
		svc := newMergeServiceForFixture(t, f)
		_, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote parent dropping b.txt", err)
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

		// Undo a.txt on trunk back to its base.
		testutil.FailErr(t, "undo a.txt on trunk", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("base a\n"), 0o644))

		reloaded := newMergeServiceForFixture(t, f)
		preview, err := reloaded.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child after undo and reload", err)
		if !slices.Contains(preview.Paths, "a.txt") {
			t.Fatalf("undone parent path a.txt missing from child preview: %v", preview.Paths)
		}
		if slices.Contains(preview.Paths, "b.txt") {
			t.Fatalf("dropped parent path b.txt reappeared after undo: %v", preview.Paths)
		}

		childOut, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child after undo and reload", err)
		if childOut.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child status = %q, want merged", childOut.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
		assertFileHolds(t, filepath.Join(f.source, "c.txt"), "child c\n")
	})
}

func newStackedParentFixture(t *testing.T) (*layeredWorkerFixture, *api.WorkerTask) {
	t.Helper()
	source := t.TempDir()
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(source, "a.txt"), []byte("base a\n"), 0o644))
	testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(source, "b.txt"), []byte("base b\n"), 0o644))
	f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))
	parent := f.claim(t)
	parent = f.completeWithChange(t, parent, func() {
		testutil.FailErr(t, "parent a.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "a.txt"), []byte("parent a\n"), 0o644))
		testutil.FailErr(t, "parent b.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "b.txt"), []byte("parent b\n"), 0o644))
	})
	return f, parent
}

func claimStackedChildWrite(t *testing.T, f *layeredWorkerFixture, baseID, rel, body string) *api.WorkerTask {
	t.Helper()
	child := f.claimChild(t, baseID)
	return f.completeWithChange(t, child, func() {
		testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(child.WorkspaceRoot, rel), []byte(body), 0o644))
	})
}

func TestStackedLandingPreservesPriorDroppedPathsAcrossPartialUndo(t *testing.T) {
	f, parent := newStackedParentFixture(t)
	child1 := claimStackedChildWrite(t, f, parent.ID, "c.txt", "child c\n")
	child2 := claimStackedChildWrite(t, f, parent.ID, "d.txt", "child2 d\n")
	grandchild := claimStackedChildWrite(t, f, child1.ID, "g.txt", "grandchild g\n")

	svc := newMergeServiceForFixture(t, f)
	_, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{
			Path:   "b.txt",
			Action: api.WorkerPromoteResolutionActionDrop,
		}},
	})
	testutil.FailErr(t, "promote parent dropping b.txt", err)
	assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

	// Undo a.txt on trunk back to its base, then land child1 (re-applying a.txt and c.txt).
	testutil.FailErr(t, "undo a.txt on trunk", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("base a\n"), 0o644))
	reloaded1 := newMergeServiceForFixture(t, f)
	out1, err := reloaded1.PromoteOverlay(t.Context(), "", child1.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote child1", err)
	if out1.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("child1 status = %q, want merged", out1.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
	assertFileHolds(t, filepath.Join(f.source, "c.txt"), "child c\n")

	// Reload from disk: a subsequent child on P must NOT revive dropped b.txt.
	reloaded2 := newMergeServiceForFixture(t, f)
	preview2, err := reloaded2.PreviewForSession(t.Context(), "", child2.ID, PromoteDetailFull, nil)
	testutil.FailErr(t, "preview child2", err)
	if slices.Contains(preview2.ChangedPaths, "b.txt") || slices.Contains(preview2.Paths, "b.txt") {
		t.Fatalf("dropped b.txt revived in child2 preview: changed=%v paths=%v", preview2.ChangedPaths, preview2.Paths)
	}
	out2, err := reloaded2.PromoteOverlay(t.Context(), "", child2.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote child2", err)
	if out2.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("child2 status = %q, want merged", out2.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
	assertFileHolds(t, filepath.Join(f.source, "d.txt"), "child2 d\n")

	// Reload from disk: a grandchild through C1 must NOT revive dropped b.txt either.
	reloaded3 := newMergeServiceForFixture(t, f)
	previewG, err := reloaded3.PreviewForSession(t.Context(), "", grandchild.ID, PromoteDetailFull, nil)
	testutil.FailErr(t, "preview grandchild", err)
	if slices.Contains(previewG.ChangedPaths, "b.txt") || slices.Contains(previewG.Paths, "b.txt") {
		t.Fatalf("dropped b.txt revived in grandchild preview: changed=%v paths=%v", previewG.ChangedPaths, previewG.Paths)
	}
	outG, err := reloaded3.PromoteOverlay(t.Context(), "", grandchild.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote grandchild", err)
	if outG.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("grandchild status = %q, want merged", outG.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
	assertFileHolds(t, filepath.Join(f.source, "g.txt"), "grandchild g\n")
}

func TestStackedLandingRollbackAndExplicitParentOverride(t *testing.T) {
	t.Run("failed_landing_and_rollback_preserves_prior_dropped_receipt", func(t *testing.T) {
		f, parent := newStackedParentFixture(t)
		child1 := claimStackedChildWrite(t, f, parent.ID, "c1.txt", "child1\n")
		child2 := claimStackedChildWrite(t, f, parent.ID, "c2.txt", "child2\n")
		child3 := claimStackedChildWrite(t, f, parent.ID, "c3.txt", "child3\n")

		// Land child1 dropping parent's b.txt (creates P's LandingReceipt with b.txt dropped).
		svc := newMergeServiceForFixture(t, f)
		out1, err := svc.PromoteOverlay(t.Context(), "", child1.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote child1 dropping b.txt", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child1 status = %q, want merged", out1.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

		// Undo a.txt on disk, then fail child2 at commit so its stacked landing rolls back after updating P.json.
		testutil.FailErr(t, "undo a.txt", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("base a\n"), 0o644))
		_, err = f.db.ExecContext(t.Context(), `CREATE TRIGGER reject_child2_commit BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		testutil.FailErr(t, "install commit fault", err)
		reloadedFail := newMergeServiceForFixture(t, f)
		if _, err := reloadedFail.PromoteOverlay(t.Context(), "", child2.ID, api.PromoteOverlayInput{}); err == nil {
			t.Fatal("expected child2 promotion to fail on commit trigger")
		}
		_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER reject_child2_commit`)
		testutil.FailErr(t, "drop commit fault", err)
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "base a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

		// Reload from disk: P's prior dropped decision on b.txt must survive child2's rollback.
		reloadedAfter := newMergeServiceForFixture(t, f)
		preview3, err := reloadedAfter.PreviewForSession(t.Context(), "", child3.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child3 after rollback", err)
		if slices.Contains(preview3.Paths, "b.txt") {
			t.Fatalf("rollback erased prior dropped decision on b.txt: paths=%v", preview3.Paths)
		}
		if !slices.Contains(preview3.Paths, "a.txt") {
			t.Fatalf("undone a.txt missing from child3 preview: paths=%v", preview3.Paths)
		}
		out3, err := reloadedAfter.PromoteOverlay(t.Context(), "", child3.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child3 after rollback", err)
		if out3.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child3 status = %q, want merged", out3.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "parent a\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")
		assertFileHolds(t, filepath.Join(f.source, "c3.txt"), "child3\n")
	})

	t.Run("later_explicit_landing_of_parent_overrides_earlier_stacked_drop", func(t *testing.T) {
		f, parent := newStackedParentFixture(t)
		child1 := claimStackedChildWrite(t, f, parent.ID, "c1.txt", "child1\n")
		child2 := claimStackedChildWrite(t, f, parent.ID, "c2.txt", "child2\n")

		svc := newMergeServiceForFixture(t, f)
		_, err := svc.PromoteOverlay(t.Context(), "", child1.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "b.txt",
				Action: api.WorkerPromoteResolutionActionDrop,
			}},
		})
		testutil.FailErr(t, "promote child1 dropping b.txt", err)
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "base b\n")

		// Explicitly land parent itself applying b.txt.
		parentOut, err := svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "explicitly promote parent", err)
		if parentOut.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("parent status = %q, want merged", parentOut.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "parent b\n")

		// Now undo b.txt on disk; reload from disk and promote child2: b.txt must be re-applied.
		testutil.FailErr(t, "undo b.txt", os.WriteFile(filepath.Join(f.source, "b.txt"), []byte("base b\n"), 0o644))
		reloaded := newMergeServiceForFixture(t, f)
		out2, err := reloaded.PromoteOverlay(t.Context(), "", child2.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child2 after explicit parent landing and undo", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child2 status = %q, want merged", out2.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "parent b\n")
		assertFileHolds(t, filepath.Join(f.source, "c2.txt"), "child2\n")
	})
}

func TestStackedWholeChainCancellationDoesNotResurrectDeletedOrRestoredPaths(t *testing.T) {
	t.Run("create_then_delete_with_and_without_undo", func(t *testing.T) {
		source := t.TempDir()
		testutil.FailErr(t, "write seed", os.WriteFile(filepath.Join(source, "seed.txt"), []byte("seed\n"), 0o644))
		f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))

		grand := f.claim(t)
		grand = f.completeWithChange(t, grand, func() {
			testutil.FailErr(t, "G creates x.txt", os.WriteFile(filepath.Join(grand.WorkspaceRoot, "x.txt"), []byte("from g\n"), 0o644))
		})
		parent := f.claimChild(t, grand.ID)
		parent = f.completeWithChange(t, parent, func() {
			testutil.FailErr(t, "P deletes x.txt", os.Remove(filepath.Join(parent.WorkspaceRoot, "x.txt")))
			testutil.FailErr(t, "P adds y.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "y.txt"), []byte("from p\n"), 0o644))
		})
		child := claimStackedChildWrite(t, f, parent.ID, "c.txt", "from c\n")

		svc := newMergeServiceForFixture(t, f)
		_, err := svc.PromoteOverlay(t.Context(), "", grand.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "land G", err)
		_, err = svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "land P", err)
		if _, statErr := os.Stat(filepath.Join(f.source, "x.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("expected x.txt absent after P landed, stat err = %v", statErr)
		}

		// Without undoing y.txt: x.txt must not reappear in child preview.
		reloadedNoUndo := newMergeServiceForFixture(t, f)
		prevNoUndo, err := reloadedNoUndo.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child without undo", err)
		if slices.Contains(prevNoUndo.Paths, "x.txt") || slices.Contains(prevNoUndo.ChangedPaths, "x.txt") {
			t.Fatalf("cancelled x.txt reappeared without undo: paths=%v changed=%v", prevNoUndo.Paths, prevNoUndo.ChangedPaths)
		}

		// Undo y.txt on disk, reload from disk, preview and apply child: y.txt and c.txt land, x.txt stays absent.
		testutil.FailErr(t, "undo y.txt", os.Remove(filepath.Join(f.source, "y.txt")))
		reloaded := newMergeServiceForFixture(t, f)
		prev, err := reloaded.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child after undo", err)
		if slices.Contains(prev.Paths, "x.txt") || slices.Contains(prev.ChangedPaths, "x.txt") {
			t.Fatalf("cancelled x.txt reappeared after y undo: paths=%v changed=%v", prev.Paths, prev.ChangedPaths)
		}
		if !slices.Contains(prev.Paths, "y.txt") || !slices.Contains(prev.Paths, "c.txt") {
			t.Fatalf("expected y.txt and c.txt in preview, got %v", prev.Paths)
		}
		out, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child status = %q, want merged", out.Status)
		}
		if _, statErr := os.Stat(filepath.Join(f.source, "x.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("child resurrected deleted x.txt, stat err = %v", statErr)
		}
		assertFileHolds(t, filepath.Join(f.source, "y.txt"), "from p\n")
		assertFileHolds(t, filepath.Join(f.source, "c.txt"), "from c\n")
	})

	t.Run("modify_then_restore_original_bytes", func(t *testing.T) {
		source := t.TempDir()
		testutil.FailErr(t, "write x.txt", os.WriteFile(filepath.Join(source, "x.txt"), []byte("orig\n"), 0o644))
		f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))

		grand := f.claim(t)
		grand = f.completeWithChange(t, grand, func() {
			testutil.FailErr(t, "G edits x.txt", os.WriteFile(filepath.Join(grand.WorkspaceRoot, "x.txt"), []byte("from g\n"), 0o644))
		})
		parent := f.claimChild(t, grand.ID)
		parent = f.completeWithChange(t, parent, func() {
			testutil.FailErr(t, "P restores x.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "x.txt"), []byte("orig\n"), 0o644))
			testutil.FailErr(t, "P adds y.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "y.txt"), []byte("from p\n"), 0o644))
		})
		child := claimStackedChildWrite(t, f, parent.ID, "c.txt", "from c\n")

		svc := newMergeServiceForFixture(t, f)
		_, err := svc.PromoteOverlay(t.Context(), "", grand.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "land G", err)
		_, err = svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "land P", err)
		testutil.FailErr(t, "undo y.txt", os.Remove(filepath.Join(f.source, "y.txt")))

		reloaded := newMergeServiceForFixture(t, f)
		prev, err := reloaded.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview child", err)
		if slices.Contains(prev.Paths, "x.txt") || slices.Contains(prev.ChangedPaths, "x.txt") {
			t.Fatalf("restored x.txt reappeared in preview: paths=%v changed=%v", prev.Paths, prev.ChangedPaths)
		}
		out, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote child", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("child status = %q, want merged", out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "x.txt"), "orig\n")
		assertFileHolds(t, filepath.Join(f.source, "y.txt"), "from p\n")
		assertFileHolds(t, filepath.Join(f.source, "c.txt"), "from c\n")
	})
}

func TestStackedOrderAdviceExcludesIncludedAncestorsButKeepsRealSiblings(t *testing.T) {
	source := t.TempDir()
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(source, "a.txt"), []byte("base a\n"), 0o644))
	testutil.FailErr(t, "write s.txt", os.WriteFile(filepath.Join(source, "s.txt"), []byte("base s\n"), 0o644))
	f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))

	parent := f.claim(t)
	parent = f.completeWithChange(t, parent, func() {
		testutil.FailErr(t, "parent a.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "a.txt"), []byte("parent a\n"), 0o644))
		testutil.FailErr(t, "parent s.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "s.txt"), []byte("parent s\n"), 0o644))
	})
	child := claimStackedChildWrite(t, f, parent.ID, "c.txt", "child c\n")

	sibling := f.claim(t)
	sibling = f.completeWithChange(t, sibling, func() {
		testutil.FailErr(t, "sibling s.txt", os.WriteFile(filepath.Join(sibling.WorkspaceRoot, "s.txt"), []byte("sibling s\n"), 0o644))
	})

	svc := newMergeServiceForFixture(t, f)
	svc.Sessions = overlayPendingSessionLister{queue: f.queue, ids: []string{parent.ID, child.ID, sibling.ID}}
	prev, err := svc.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
	testutil.FailErr(t, "preview child with sessions", err)

	if slices.Contains(prev.OverlapJobIDs, parent.ID) {
		t.Fatalf("included pending ancestor %s reported as competing sibling: %v", parent.ID, prev.OverlapJobIDs)
	}
	if !slices.Contains(prev.OverlapJobIDs, sibling.ID) {
		t.Fatalf("real competing sibling %s missing from OverlapJobIDs: %v", sibling.ID, prev.OverlapJobIDs)
	}
	for _, row := range prev.PathStatus {
		if row.Path == "a.txt" && row.PromoteOrder != "" && row.PromoteOrder != api.WorkerPromoteOrderIndependent {
			t.Fatalf("ancestor-only path a.txt flagged with competing order: %+v", row)
		}
	}
}

func TestStackedWholeChainIntermediateUndoAndTrunkEdits(t *testing.T) {
	for _, startKind := range []string{"preexisting", "created"} {
		t.Run(startKind, func(t *testing.T) {
			cases := []struct {
				name           string
				trunkAbsent    bool
				trunkBody      string
				wantInPreview  bool
				wantFinalOnDsk string
			}{
				{name: "undo_to_g_replays_p", trunkBody: "g\n", wantInPreview: true, wantFinalOnDsk: "p\n"},
				{name: "undo_to_base_replays_g_and_p", trunkAbsent: startKind == "created", trunkBody: "original\n", wantInPreview: true, wantFinalOnDsk: "p\n"},
				{name: "unchanged_p_stands", trunkBody: "p\n", wantInPreview: false, wantFinalOnDsk: "p\n"},
				{name: "unrelated_trunk_edit_stands", trunkBody: "unrelated\n", wantInPreview: false, wantFinalOnDsk: "unrelated\n"},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					source := t.TempDir()
					testutil.FailErr(t, "write seed", os.WriteFile(filepath.Join(source, "seed.txt"), []byte("seed\n"), 0o644))
					if startKind == "preexisting" {
						testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(source, "a.txt"), []byte("original\n"), 0o644))
					}
					f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
					t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))

					grand := f.claim(t)
					grand = f.completeWithChange(t, grand, func() {
						testutil.FailErr(t, "G writes a.txt", os.WriteFile(filepath.Join(grand.WorkspaceRoot, "a.txt"), []byte("g\n"), 0o644))
					})
					parent := f.claimChild(t, grand.ID)
					parent = f.completeWithChange(t, parent, func() {
						testutil.FailErr(t, "P edits a.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "a.txt"), []byte("p\n"), 0o644))
					})
					child := claimStackedChildWrite(t, f, parent.ID, "c.txt", "c\n")

					svc := newMergeServiceForFixture(t, f)
					_, err := svc.PromoteOverlay(t.Context(), "", grand.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "land G", err)
					_, err = svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "land P", err)

					if tc.trunkAbsent {
						testutil.FailErr(t, "remove trunk a.txt", os.Remove(filepath.Join(f.source, "a.txt")))
					} else {
						testutil.FailErr(t, "set trunk a.txt", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte(tc.trunkBody), 0o644))
					}

					reloaded := newMergeServiceForFixture(t, f)
					prev, err := reloaded.PreviewForSession(t.Context(), "", child.ID, PromoteDetailFull, nil)
					testutil.FailErr(t, "preview child", err)
					gotInPreview := slices.Contains(prev.Paths, "a.txt")
					if gotInPreview != tc.wantInPreview {
						t.Fatalf("a.txt in preview = %v (paths=%v), want %v", gotInPreview, prev.Paths, tc.wantInPreview)
					}
					out, err := reloaded.PromoteOverlay(t.Context(), "", child.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "promote child", err)
					if out.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("child status = %q, want merged", out.Status)
					}
					assertFileHolds(t, filepath.Join(f.source, "a.txt"), tc.wantFinalOnDsk)
					assertFileHolds(t, filepath.Join(f.source, "c.txt"), "c\n")
				})
			}
		})
	}
}

func TestStackedMultiAncestorUndoDropPersistsAcrossAllContributors(t *testing.T) {
	source := t.TempDir()
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(source, "a.txt"), []byte("original\n"), 0o644))
	f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))

	grand := f.claim(t)
	grand = f.completeWithChange(t, grand, func() {
		testutil.FailErr(t, "G edits a.txt", os.WriteFile(filepath.Join(grand.WorkspaceRoot, "a.txt"), []byte("g\n"), 0o644))
	})
	parent := f.claimChild(t, grand.ID)
	parent = f.completeWithChange(t, parent, func() {
		testutil.FailErr(t, "P edits a.txt", os.WriteFile(filepath.Join(parent.WorkspaceRoot, "a.txt"), []byte("p\n"), 0o644))
	})
	child1 := claimStackedChildWrite(t, f, parent.ID, "c1.txt", "c1\n")
	child2 := claimStackedChildWrite(t, f, parent.ID, "c2.txt", "c2\n")
	grandchild := claimStackedChildWrite(t, f, child1.ID, "gc.txt", "gc\n")

	svc := newMergeServiceForFixture(t, f)
	_, err := svc.PromoteOverlay(t.Context(), "", grand.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land G", err)
	_, err = svc.PromoteOverlay(t.Context(), "", parent.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land P", err)

	// Revert a.txt to original, then land child1 dropping a.txt.
	testutil.FailErr(t, "revert a.txt to original", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("original\n"), 0o644))
	reloaded1 := newMergeServiceForFixture(t, f)
	out1, err := reloaded1.PromoteOverlay(t.Context(), "", child1.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{
			Path:   "a.txt",
			Action: api.WorkerPromoteResolutionActionDrop,
		}},
	})
	testutil.FailErr(t, "promote child1 dropping a.txt", err)
	if out1.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("child1 status = %q, want merged", out1.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "a.txt"), "original\n")

	// Reload from disk: neither sibling child2 nor grandchild may resurrect G's edit to a.txt.
	for _, next := range []struct {
		label string
		task  *api.WorkerTask
		file  string
		want  string
	}{
		{label: "sibling_child2", task: child2, file: "c2.txt", want: "c2\n"},
		{label: "grandchild", task: grandchild, file: "gc.txt", want: "gc\n"},
	} {
		reloaded := newMergeServiceForFixture(t, f)
		prev, err := reloaded.PreviewForSession(t.Context(), "", next.task.ID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview "+next.label, err)
		if slices.Contains(prev.Paths, "a.txt") || slices.Contains(prev.ChangedPaths, "a.txt") {
			t.Fatalf("%s revived dropped a.txt in preview: paths=%v changed=%v", next.label, prev.Paths, prev.ChangedPaths)
		}
		out, err := reloaded.PromoteOverlay(t.Context(), "", next.task.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote "+next.label, err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("%s status = %q, want merged", next.label, out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "original\n")
		assertFileHolds(t, filepath.Join(f.source, next.file), next.want)
	}
}

func TestOpenLiveOverlayPredicateMatchesFilterLiveOverlays(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "pred-sess", testdbseed.DefaultProjectID)

	scopes := []struct {
		name  string
		raw   any
		scope *api.TaskScope
	}{
		{name: "write", raw: `{"mode":"write"}`, scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
		{name: "read", raw: `{"mode":"read"}`, scope: &api.TaskScope{Mode: api.TaskScopeModeRead}},
		{name: "empty", raw: "", scope: nil},
		{name: "null", raw: nil, scope: nil},
	}
	statuses := []api.WorkerStatus{
		api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusRunning, api.WorkerStatusWaiting,
		api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled,
	}
	merges := []api.WorkerMergeStatus{
		"", api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying,
		api.WorkerMergeStatusRebasing, api.WorkerMergeStatusMerged,
		api.WorkerMergeStatusRejected, api.WorkerMergeStatusAborted, api.WorkerMergeStatusOrphaned,
	}
	relpaths := []string{"", "worker-branches/lane-1"}

	idx := 0
	for _, sc := range scopes {
		for _, st := range statuses {
			for _, ms := range merges {
				for _, rel := range relpaths {
					idx++
					id := "job-" + string(st) + "-" + sc.name + "-" + string(ms) + "-" + string(rune('a'+idx%26))
					if rel != "" {
						id += "-ws"
					}
					holdReason := ""
					if st == api.WorkerStatusHeld {
						holdReason = "pause"
					}
					_, err := sqlDB.ExecContext(ctx, `
						INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, hold_reason, scope_json, workspace_relpath, merge_status, prompt, brief, created_at)
						VALUES (?, ?, 'pred-sess', 'implementer', ?, ?, ?, ?, ?, 'p', 'b', '2026-01-01T00:00:00Z')`,
						id, testdbseed.DefaultProjectID, string(st), holdReason, sc.raw, rel, string(ms),
					)
					testutil.FailErr(t, "seed "+id, err)

					var sqlMatch int
					err = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs c WHERE c.id = ? AND `+migrations.OpenLiveOverlayPredicateSQL, id).Scan(&sqlMatch)
					testutil.FailErr(t, "query "+id, err)

					goMatch := len(filterLiveOverlays([]api.WorkerTask{{
						ID:            id,
						Status:        st,
						Scope:         sc.scope,
						WorkspaceRoot: rel,
						MergeStatus:   ms,
					}}))
					if sqlMatch != goMatch {
						t.Fatalf("%s (scope=%s status=%s merge=%q rel=%q): SQL=%d Go=%d", id, sc.name, st, ms, rel, sqlMatch, goMatch)
					}
				}
			}
		}
	}
}

func TestFinishedChildWithUnknownBaseRefusesPromoteAndOffersWorkingWayOut(t *testing.T) {
	ctx := t.Context()
	fixture := newLayeredWorkerFixture(t, nil)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(fixture.branches))

	// Create a completed write worker with a real change, then simulate an upgraded
	// finished child whose scope_json names a missing base and has no base dependency.
	child := fixture.claim(t)
	t.Cleanup(func() {
		_ = fixture.manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: child.ID, Root: child.WorkspaceRoot})
	})
	childDone := fixture.completeWithChange(t, child, func() {
		testutil.FailErr(t, "write child.go", os.WriteFile(filepath.Join(child.WorkspaceRoot, "child.go"), []byte("package child\n"), 0o644))
	})
	_, err := fixture.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json = '{"mode":"write","base_overlay_id":"missing-base-job"}' WHERE id = ?`, childDone.ID)
	testutil.FailErr(t, "set unknown base_overlay_id", err)

	svc := newMergeServiceForFixture(t, fixture)
	svc.Lanes = &WorkerLanes{Records: workerrecords.New(fixture.db)}

	// Preview stays readable so the coordinator/person can inspect the child's changes.
	preview, err := svc.PreviewForSession(ctx, childDone.ParentSessionID, childDone.ID, "", nil)
	testutil.FailErr(t, "PreviewForSession on unknown-base child", err)
	if len(preview.Paths) == 0 {
		t.Fatalf("expected readable preview paths, got %+v", preview)
	}

	checkRefused := func() {
		t.Helper()
		_, err := svc.PromoteOverlay(ctx, childDone.ParentSessionID, childDone.ID, api.PromoteOverlayInput{})
		var refused *toolrejection.ToolReject
		if !errors.As(err, &refused) || refused.Code != policycode.OverlayPromoteBaseUnavailable {
			t.Fatalf("PromoteOverlay = %v, want %s", err, policycode.OverlayPromoteBaseUnavailable)
		}
		if _, err := os.Stat(filepath.Join(fixture.source, "child.go")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("refused landing touched child.go: %v", err)
		}
	}
	checkRefused()

	// A landed job in another chat is not proof that this base landed.
	testdbseed.InsertSession(t, fixture.db, "other-chat", testdbseed.DefaultProjectID)
	_, err = fixture.db.ExecContext(ctx, `INSERT INTO worker_jobs (
		id, project_id, parent_session_id, agent_type, status, merge_status, prompt, brief, created_at
	) VALUES ('missing-base-job', ?, 'other-chat', 'implementer', 'complete', 'merged', 'p', 'b', '2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "record another chat's landing", err)
	checkRefused()

	fresh := fixture.claim(t)
	t.Cleanup(func() {
		_ = fixture.manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: fresh.ID, Root: fresh.WorkspaceRoot})
	})
	freshDone := fixture.completeWithChange(t, fresh, func() {
		testutil.FailErr(t, "write child.go in fresh worker", os.WriteFile(filepath.Join(fresh.WorkspaceRoot, "child.go"), []byte("package child\n"), 0o644))
	})
	_, err = svc.RejectOverlay(ctx, childDone.ParentSessionID, childDone.ID, "replaced from current source")
	testutil.FailErr(t, "RejectOverlay on unknown-base child", err)
	promoted, err := svc.PromoteOverlay(ctx, freshDone.ParentSessionID, freshDone.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay on fresh worker", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("fresh worker promote status = %q, want merged", promoted.Status)
	}
	assertFileHolds(t, filepath.Join(fixture.source, "child.go"), "package child\n")
}
