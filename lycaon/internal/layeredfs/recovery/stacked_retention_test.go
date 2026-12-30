package recovery_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStackedWorkerParentContinuationEvictionAndBothPromotionOrders(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	// 1. Parent worker modifies app.go, creates parent_only.txt, deletes sub/dir.txt, and publishes cp-parent-A.
	parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent"))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, parentView.ViewID) }()

	qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
	qpParentOnly := layeredfs.QualifiedPath{RootID: "primary", Rel: "parent_only.txt"}
	qpSubDir := layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/dir.txt"}
	qpChildOnly := layeredfs.QualifiedPath{RootID: "primary", Rel: "child_only.txt"}

	_, _ = parentView.Core.WriteFile(qpApp, []byte("package main // v1-parent\n"), 0o644)
	_, _ = parentView.Core.WriteFile(qpParentOnly, []byte("parent-secret\n"), 0o644)
	_ = parentView.Core.Unlink(qpSubDir, false)

	parentPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             parentView.Core,
		Store:            fx.cpStore,
		WorkerID:         "worker-parent",
		TaskID:           "task-stack",
		ProjectID:        "proj-stack",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-parent", cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	if _, err := parentPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-parent-A"}); err != nil {
		testutil.FailErr(t, "parentPub.Publish failed", err)
	}
	_ = fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion:             recovery.FormatVersion,
		WorkerID:                  "worker-parent",
		ViewID:                    parentView.ViewID,
		TaskID:                    "task-stack",
		ProjectID:                 "proj-stack",
		AdapterID:                 fx.mountedAdp.ID(),
		LastPublishedCheckpointID: "cp-parent-A",
	})

	// 2. Prepare stacked child worker over cp-parent-A.
	stackedSess, err := fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
		ChildWorkerID:      "worker-child",
		ChildViewID:        "view-child",
		TaskID:             "task-stack",
		ProjectID:          "proj-stack",
		ParentCheckpointID: "cp-parent-A",
		AdapterID:          fx.mountedAdp.ID(),
		Prepare:            prepareStackedOver(fx.mountedAdp, fx.prepareRequest("view-child"), "worker-child", fx.gitMgr),
	})
	if err != nil {
		t.Fatalf("PrepareStackedWorkerView: %v", err)
	}
	defer func() { _, _ = fx.mountedAdp.Release(ctx, stackedSess.ChildViewID) }()

	// 3. Parent continues mutating its own working view and attempts to evict/GC cp-parent-A.
	_, _ = parentView.Core.WriteFile(qpApp, []byte("package main // parent-diverged-later\n"), 0o644)
	_ = parentView.Core.Unlink(qpParentOnly, false)

	gcRep, err := fx.coord.CollectGarbage(ctx)
	if err != nil || !slices.Contains(gcRep.RetainedCheckpoints, "cp-parent-A") {
		t.Fatalf("expected cp-parent-A retained by GC, got %+v err=%v", gcRep, err)
	}

	// Verify child still reads immutable cp-parent-A over live trunk.
	childCore := stackedSess.PreparedView.Core
	if got, rErr := childCore.ReadFile(qpApp); rErr != nil || !bytes.Equal(got, []byte("package main // v1-parent\n")) {
		t.Fatalf("child app.go mutated by parent continuation: got %q err=%v", string(got), rErr)
	}
	if got, rErr := childCore.ReadFile(qpParentOnly); rErr != nil || !bytes.Equal(got, []byte("parent-secret\n")) {
		t.Fatalf("child parent_only.txt missing: got %q err=%v", string(got), rErr)
	}
	if _, sErr := childCore.Lstat(qpSubDir); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("expected sub/dir.txt whiteout preserved in child, got %v", sErr)
	}

	// 4. Child modifies app.go, creates child_only.txt, and publishes cp-child-C.
	_, _ = childCore.WriteFile(qpApp, []byte("package main // v2-child\n"), 0o644)
	_, _ = childCore.WriteFile(qpChildOnly, []byte("child-feature\n"), 0o644)

	childPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:              childCore,
		Store:             fx.cpStore,
		WorkerID:          "worker-child",
		TaskID:            "task-stack",
		ProjectID:         "proj-stack",
		SourceGeneration:  "gen-1",
		SelectedRoots:     []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		ParentCheckpoints: stackedSess.Parents.CheckpointIDs,
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-child", cpID, blobs, gitObjs, stackedSess.Parents.CheckpointIDs)
			},
		},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	if _, err := childPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-child-C"}); err != nil {
		testutil.FailErr(t, "childPub.Publish failed", err)
	}

	// 5. Verify both promotion orders produce identical, non-duplicated trunk state.
	verifyStackedPromotionOrders(t, fx)
}

func verifyStackedPromotionOrders(t *testing.T, fx *recoveryFixture) {
	t.Helper()
	ctx := t.Context()

	// Order 1: Child promotes directly before parent lands (even when trunk has matching prose).
	trunkDirect := filepath.Join(fx.baseDir, "trunk-direct")
	copyDirForTest(t, fx.trunkDir, trunkDirect)
	writeFile(t, filepath.Join(trunkDirect, "NOTES.md"), "Prose mentioning cp-parent-A and parent-secret\n")

	promoterDirect, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store:       fx.cpStore,
		TargetRoots: map[string]string{"primary": trunkDirect},
		PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "checkpoint.NewPromoter failed", err)
	_, err = fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkDirect},
		Promoter:          promoterDirect,
		Unlanded:          []string{"cp-parent-A"},
	})
	if err != nil {
		t.Fatalf("ResolveStackedPromotionPlan (direct): %v", err)
	}
	if err := promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkDirect},
		Promoter:          promoterDirect,
		Unlanded:          []string{"cp-parent-A"},
		TransactionID:     "tx-direct-child-C",
	}); err != nil {
		t.Fatalf("PromoteStackedCheckpoint (direct): %v", err)
	}
	assertExpectedStackedTrunk(t, trunkDirect)

	// Order 2: Parent promotes first, then Child promotes.
	trunkSeq := filepath.Join(fx.baseDir, "trunk-seq")
	copyDirForTest(t, fx.trunkDir, trunkSeq)
	promoterSeq, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store:       fx.cpStore,
		TargetRoots: map[string]string{"primary": trunkSeq},
		PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "checkpoint.NewPromoter failed", err)
	prevParent, err := promoterSeq.Preview(ctx, checkpoint.PreviewRequest{CheckpointID: "cp-parent-A"})
	testutil.FailErr(t, "promoterSeq.Preview failed", err)
	parentTxn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "parent"})
	testutil.FailErr(t, "checkpoint.BeginTransaction failed", err)
	if _, err := parentTxn.ApplyCheckpoint(ctx, promoterSeq, checkpoint.ApplyRequest{TransactionID: "tx-cp-parent-A", Preview: prevParent}); err != nil {
		testutil.FailErr(t, "parentTxn.ApplyCheckpoint failed", err)
	}
	if err := parentTxn.Commit(); err != nil {
		testutil.FailErr(t, "parentTxn.Commit failed", err)
	}

	_, err = fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkSeq},
		Promoter:          promoterSeq,
	})
	if err != nil {
		t.Fatalf("ResolveStackedPromotionPlan (parent-then-child): %v", err)
	}
	if err := promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkSeq},
		Promoter:          promoterSeq,
		TransactionID:     "tx-seq-child-C",
	}); err != nil {
		t.Fatalf("PromoteStackedCheckpoint (parent-then-child): %v", err)
	}
	assertExpectedStackedTrunk(t, trunkSeq)
}

func assertExpectedStackedTrunk(t *testing.T, rootDir string) {
	t.Helper()
	gotApp, err := os.ReadFile(filepath.Join(rootDir, "app.go"))
	if err != nil || string(gotApp) != "package main // v2-child\n" {
		t.Fatalf("unexpected app.go in %s: %q err=%v", rootDir, string(gotApp), err)
	}
	gotParent, err := os.ReadFile(filepath.Join(rootDir, "parent_only.txt"))
	if err != nil || string(gotParent) != "parent-secret\n" {
		t.Fatalf("unexpected parent_only.txt in %s: %q err=%v", rootDir, string(gotParent), err)
	}
	gotChild, err := os.ReadFile(filepath.Join(rootDir, "child_only.txt"))
	if err != nil || string(gotChild) != "child-feature\n" {
		t.Fatalf("unexpected child_only.txt in %s: %q err=%v", rootDir, string(gotChild), err)
	}
	if _, err := os.Stat(filepath.Join(rootDir, "sub", "dir.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sub/dir.txt deleted in %s, got err=%v", rootDir, err)
	}
}

func TestEvictDisposableWorkingMaterialAndGarbageCollection(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	view, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-evict"))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, view.ViewID) }()

	qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
	_, _ = view.Core.WriteFile(qpApp, []byte("package main // evict-v1\n"), 0o644)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             view.Core,
		Store:            fx.cpStore,
		WorkerID:         "worker-evict",
		TaskID:           "t-ev",
		ProjectID:        "p-ev",
		SourceGeneration: "g-ev",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-evict", cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	pubRes, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-evict-1"})
	testutil.FailErr(t, "pub.Publish failed", err)
	_ = fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion:             recovery.FormatVersion,
		WorkerID:                  "worker-evict",
		ViewID:                    view.ViewID,
		TaskID:                    "t-ev",
		ProjectID:                 "p-ev",
		AdapterID:                 fx.mountedAdp.ID(),
		LastPublishedCheckpointID: "cp-evict-1",
		BackingDir:                view.BackingDir,
	})

	verify := func(m checkpoint.Manifest) error {
		if m.CheckpointID != "cp-evict-2" {
			t.Fatalf("unexpected eviction from %s", m.CheckpointID)
		}
		return nil
	}
	// Write unsealed mutation: EvictDisposableWorkingMaterial must refuse.
	unsealed := []byte("package main // evict-v2-unsealed\n")
	_, err = view.Core.WriteFile(qpApp, unsealed, 0o644)
	testutil.FailErr(t, "write after publication", err)
	working := filepath.Join(view.BackingDir, "working")
	testutil.FailErr(t, "refuse listing", os.Chmod(working, 0o100))
	t.Cleanup(func() { _ = os.Chmod(working, 0o700) })
	if err := releaseWorker(t, fx.coord, "worker-evict"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("release after failed listing = %v", err)
	}
	testutil.FailErr(t, "allow listing", os.Chmod(working, 0o700))
	data, err := view.Core.ReadFile(qpApp)
	if err != nil || !bytes.Equal(data, unsealed) {
		t.Fatalf("working bytes after failed listing = %q, %v", data, err)
	}
	if _, err := fx.coord.ProveWorkerRelease(ctx, "worker-evict", nil); !errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
		t.Fatalf("expected ErrEvictUnsealedWorkRefused for unsealed mutation, got %v", err)
	}

	// Publish cp-evict-2 to seal the mutation, then EvictDisposableWorkingMaterial must succeed.
	if _, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-evict-2"}); err != nil {
		testutil.FailErr(t, "pub.Publish failed", err)
	}
	_ = fx.coord.RecordTransition("worker-evict", view.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-evict-2", "publish", nil, false)

	_, err = fx.mountedAdp.Release(ctx, view.ViewID)
	testutil.FailErr(t, "disconnect before eviction", err)
	proof, err := fx.coord.ProveWorkerRelease(ctx, "worker-evict", nil)
	testutil.FailErr(t, "inspect disconnected view", err)
	testutil.FailErr(t, "refuse eviction listing", os.Chmod(working, 0o100))
	_, err = fx.coord.EvictDisposableWorkingMaterial(ctx, proof, func(checkpoint.Manifest) error {
		t.Fatal("cleared a tree before accounting for inaccessible storage")
		return nil
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("eviction after failed listing = %v", err)
	}
	testutil.FailErr(t, "restore eviction listing", os.Chmod(working, 0o700))
	evRep, err := fx.coord.EvictDisposableWorkingMaterial(ctx, proof, verify)
	if err != nil || evRep.ReclaimedBytes <= 0 {
		t.Fatalf("expected EvictDisposableWorkingMaterial to reclaim bytes, got %+v err=%v", evRep, err)
	}

	// Write an unreferenced blob and an orphaned staged checkpoint; GC must collect them while keeping
	// cp-evict-1 and cp-evict-2 blobs.
	orphanSHA, _, err := fx.cpStore.WriteBlobBytes([]byte("orphan-unreferenced-blob-payload\n"))
	testutil.FailErr(t, "fx.cpStore.WriteBlobBytes failed", err)
	orphanCP := filepath.Join(fx.cpStore.RootDir(), "checkpoints", "cp-orphan-tmp")
	_ = os.MkdirAll(orphanCP, 0o700)
	writeFile(t, filepath.Join(orphanCP, "manifest.json.tmp"), "{}")

	gcRep, err := fx.coord.CollectGarbage(ctx)
	if err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}
	if !slices.Contains(gcRep.CollectedBlobs, orphanSHA) || !slices.Contains(gcRep.CollectedCheckpoints, "cp-orphan-tmp") {
		t.Fatalf("expected orphan blob and staged checkpoint collected, got %+v", gcRep)
	}
	for _, e := range pubRes.Manifest.Entries {
		if e.Final.SHA256 != "" && !slices.Contains(gcRep.RetainedBlobs, e.Final.SHA256) {
			t.Fatalf("expected referenced blob %s retained", e.Final.SHA256)
		}
	}
}

func copyDirForTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	}); err != nil {
		testutil.FailErr(t, "filepath.WalkDir failed", err)
	}
}

// prepareStackedOver prepares a child directly on an adapter, as a claim does for a real worker.
func prepareStackedOver(adp adapter.Adapter, req adapter.PrepareRequest, workerID string, git *privategit.Manager) func(context.Context, recovery.StackedParents) (*adapter.PreparedView, error) {
	return func(ctx context.Context, parents recovery.StackedParents) (*adapter.PreparedView, error) {
		req.WorkerID, req.ParentLayers, req.GitInterceptor = workerID, parents.Layers, git
		return adp.Prepare(ctx, req)
	}
}

// promoteStackedAndCommit runs a stacked promotion through a complete transaction.
func promoteStackedAndCommit(t *testing.T, coord *recovery.Coordinator, req recovery.StackedPromotionRequest) error {
	t.Helper()
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "stacked"})
	if err != nil {
		return err
	}
	req.Transaction = txn
	if _, err := coord.PromoteStackedCheckpoint(t.Context(), req); err != nil {
		return err
	}
	if err := txn.Commit(); err != nil {
		return err
	}
	return coord.SettleStackedPromotion(req.ChildCheckpointID)
}

func TestUndecidedParentResultOutlivesFailedOrRemovedStackedChild(t *testing.T) {
	publishParent := func(t *testing.T, fx *recoveryFixture) {
		t.Helper()
		ctx := t.Context()
		parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent"))
		testutil.FailErr(t, "prepare parent", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, parentView.ViewID) }()
		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "parent_only.txt"}
		_, err = parentView.Core.WriteFile(qp, []byte("parent-secret\n"), 0o644)
		testutil.FailErr(t, "write parent file", err)
		parentPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core:             parentView.Core,
			Store:            fx.cpStore,
			WorkerID:         "worker-parent",
			TaskID:           "task-stack",
			ProjectID:        "proj-stack",
			SourceGeneration: "gen-1",
			SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			Callbacks: checkpoint.BarrierCallbacks{
				CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
					return fx.coord.CommitCheckpointRetention(cCtx, "worker-parent", cpID, blobs, gitObjs, nil)
				},
			},
		})
		testutil.FailErr(t, "new publisher", err)
		_, err = parentPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-parent-A"})
		testutil.FailErr(t, "publish parent", err)
		testutil.FailErr(t, "save parent journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion:             recovery.FormatVersion,
			WorkerID:                  "worker-parent",
			ViewID:                    parentView.ViewID,
			TaskID:                    "task-stack",
			ProjectID:                 "proj-stack",
			AdapterID:                 fx.mountedAdp.ID(),
			LastPublishedCheckpointID: "cp-parent-A",
		}))
	}

	assertParentRecovered := func(t *testing.T, fx *recoveryFixture) {
		t.Helper()
		_, err := fx.coord.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect garbage", err)
		records, err := fx.coord.ListInterruptedRecords("worker-parent")
		testutil.FailErr(t, "list parent recovery records", err)
		if len(records) != 1 {
			t.Fatalf("parent recovery records = %+v, want 1", records)
		}
		raw, err := os.ReadFile(filepath.Join(records[0].QuarantineDir, "changed", "primary", "parent_only.txt"))
		testutil.FailErr(t, "read parent bytes from recovery", err)
		if string(raw) != "parent-secret\n" {
			t.Fatalf("recovered parent bytes = %q, want %q", raw, "parent-secret\n")
		}
	}

	t.Run("preparation of child fails", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		publishParent(t, fx)

		prepErr := errors.New("child mount failed")
		_, err := fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
			ChildWorkerID:      "worker-child",
			ChildViewID:        "view-child",
			TaskID:             "task-stack",
			ProjectID:          "proj-stack",
			ParentCheckpointID: "cp-parent-A",
			AdapterID:          fx.mountedAdp.ID(),
			Prepare: func(pCtx context.Context, _ recovery.StackedParents) (*adapter.PreparedView, error) {
				// While the child holds ClaimStackedChild, the parent is released undecided.
				outlives, oErr := fx.coord.CheckpointOutlives(pCtx, "cp-parent-A")
				if oErr != nil || outlives {
					t.Errorf("CheckpointOutlives with only ClaimStackedChild = (%v, %v), want (false, nil)", outlives, oErr)
				}
				rec, pErr := fx.coord.PreserveReleasedCheckpoint(pCtx, "worker-parent", "parent released while child prepared")
				if pErr != nil || rec == nil {
					t.Errorf("PreserveReleasedCheckpoint = (%+v, %v), want record", rec, pErr)
				}
				if rErr := releaseWorker(t, fx.coord, "worker-parent"); rErr != nil {
					t.Errorf("ReleaseWorkerResult(parent): %v", rErr)
				}
				return nil, prepErr
			},
		})
		if !errors.Is(err, prepErr) {
			t.Fatalf("PrepareStackedWorkerView err = %v, want %v", err, prepErr)
		}
		assertParentRecovered(t, fx)
	})

	t.Run("child is removed without having published", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		publishParent(t, fx)

		stackedSess, err := fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
			ChildWorkerID:      "worker-child",
			ChildViewID:        "view-child",
			TaskID:             "task-stack",
			ProjectID:          "proj-stack",
			ParentCheckpointID: "cp-parent-A",
			AdapterID:          fx.mountedAdp.ID(),
			Prepare:            prepareStackedOver(fx.mountedAdp, fx.prepareRequest("view-child"), "worker-child", fx.gitMgr),
		})
		testutil.FailErr(t, "prepare stacked child", err)

		outlives, err := fx.coord.CheckpointOutlives(ctx, "cp-parent-A")
		testutil.FailErr(t, "CheckpointOutlives", err)
		if outlives {
			t.Fatal("CheckpointOutlives counted stacked child claim/journal as lasting storage")
		}
		rec, err := fx.coord.PreserveReleasedCheckpoint(ctx, "worker-parent", "parent released while child stood on it")
		testutil.FailErr(t, "PreserveReleasedCheckpoint", err)
		if rec == nil {
			t.Fatal("expected parent checkpoint preserved to recovery")
		}
		testutil.FailErr(t, "release parent", releaseWorker(t, fx.coord, "worker-parent"))

		_, err = fx.mountedAdp.Release(ctx, stackedSess.ChildViewID)
		testutil.FailErr(t, "release child view", err)
		testutil.FailErr(t, "release child", releaseWorker(t, fx.coord, "worker-child"))

		assertParentRecovered(t, fx)
	})

	t.Run("lasting claims outlive worker release and corrupt claims fall back to recovery", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		publishParent(t, fx)

		if recovery.ClaimStackedChild.OutlivesWorkers() || recovery.ClaimCheckpoint.OutlivesWorkers() || recovery.ClaimActiveView.OutlivesWorkers() {
			t.Fatal("worker-scoped claim kinds must not outlive workers")
		}
		if !recovery.ClaimPromotion.OutlivesWorkers() || !recovery.ClaimUnresolvedSettlement.OutlivesWorkers() {
			t.Fatal("promotion and unresolved-settlement claims must outlive workers")
		}

		testutil.FailErr(t, "acquire promotion claim", fx.coord.AcquireClaim(recovery.RetentionClaim{
			ClaimID:       "claim-promo-parent",
			Kind:          recovery.ClaimPromotion,
			HolderID:      "promo-1",
			WorkerID:      "worker-parent",
			CheckpointIDs: []string{"cp-parent-A"},
		}))
		outlives, err := fx.coord.CheckpointOutlives(ctx, "cp-parent-A")
		testutil.FailErr(t, "CheckpointOutlives with promotion claim", err)
		if !outlives {
			t.Fatal("expected promotion claim to hold parent checkpoint across release")
		}
		testutil.FailErr(t, "release promotion claim", fx.coord.ReleaseClaim("claim-promo-parent"))

		corrupt := filepath.Join(fx.baseDir, "recovery", "retention", "claim-corrupt.json")
		testutil.FailErr(t, "write corrupt claim", os.WriteFile(corrupt, []byte("{bad"), 0o600))
		rec, err := fx.coord.PreserveReleasedCheckpoint(ctx, "worker-parent", "corrupt claim elsewhere")
		testutil.FailErr(t, "PreserveReleasedCheckpoint with corrupt claim", err)
		if rec == nil {
			t.Fatal("expected PreserveReleasedCheckpoint to save parent when retention records cannot be read")
		}
	})
}
