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

	if err := fx.coord.EvictCheckpoint(ctx, "cp-parent-A"); !errors.Is(err, recovery.ErrEvictReferencedCheckpoint) {
		t.Fatalf("expected ErrEvictReferencedCheckpoint while stacked child pins parent, got %v", err)
	}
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
	writeFile(t, filepath.Join(trunkDirect, "NOTES.md"), "Prose mentioning cp-parent-A and parent-secret without landing receipt\n")

	promoterDirect, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store:       fx.cpStore,
		TargetRoots: map[string]string{"primary": trunkDirect},
		PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "checkpoint.NewPromoter failed", err)
	planDirect, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkDirect},
		Promoter:          promoterDirect,
	})
	if err != nil {
		t.Fatalf("ResolveStackedPromotionPlan (direct): %v", err)
	}
	if !slices.Equal(planDirect.UnlandedAncestors, []string{"cp-parent-A"}) || len(planDirect.LandedAncestors) != 0 {
		t.Fatalf("expected cp-parent-A unlanded in direct order, got landed=%v unlanded=%v", planDirect.LandedAncestors, planDirect.UnlandedAncestors)
	}
	if err := promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkDirect},
		Promoter:          promoterDirect,
		TransactionID:     "tx-direct-child-C",
	}); err != nil {
		t.Fatalf("PromoteStackedCheckpoint (direct): %v", err)
	}
	assertExpectedStackedTrunk(t, trunkDirect)

	// Order 2: Parent promotes first (recording LandingReceipt), then Child promotes.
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
	_ = fx.coord.RecordCheckpointLanded(recovery.LandingReceipt{
		CheckpointID:  "cp-parent-A",
		TransactionID: "tx-cp-parent-A",
		WorkerID:      "worker-parent",
		ProjectID:     "proj-stack",
		TargetRoots:   map[string]string{"primary": trunkSeq},
	})

	planSeq, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-C",
		TargetRoots:       map[string]string{"primary": trunkSeq},
		Promoter:          promoterSeq,
	})
	if err != nil {
		t.Fatalf("ResolveStackedPromotionPlan (parent-then-child): %v", err)
	}
	if !slices.Equal(planSeq.LandedAncestors, []string{"cp-parent-A"}) {
		t.Fatalf("expected cp-parent-A recognized as landed, got landed=%v unlanded=%v", planSeq.LandedAncestors, planSeq.UnlandedAncestors)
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
	})

	// Write unsealed mutation: EvictDisposableWorkingMaterial must refuse.
	_, _ = view.Core.WriteFile(qpApp, []byte("package main // evict-v2-unsealed\n"), 0o644)
	if _, err := fx.coord.EvictDisposableWorkingMaterial(ctx, "worker-evict", view.ViewID, view.BackingDir, nil); !errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
		t.Fatalf("expected ErrEvictUnsealedWorkRefused for unsealed mutation, got %v", err)
	}

	// Publish cp-evict-2 to seal the mutation, then EvictDisposableWorkingMaterial must succeed.
	if _, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-evict-2"}); err != nil {
		testutil.FailErr(t, "pub.Publish failed", err)
	}
	_ = fx.coord.RecordTransition("worker-evict", view.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-evict-2", "publish", nil, false)

	evRep, err := fx.coord.EvictDisposableWorkingMaterial(ctx, "worker-evict", view.ViewID, view.BackingDir, nil)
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
	if !slices.Contains(gcRep.CollectedBlobs, orphanSHA) || !slices.Contains(gcRep.CollectedStagedCheckpoints, "cp-orphan-tmp") {
		t.Fatalf("expected orphan blob and staged checkpoint collected, got %+v", gcRep)
	}
	for _, e := range pubRes.Manifest.Entries {
		if e.Final.SHA256 != "" && !slices.Contains(gcRep.RetainedBlobs, e.Final.SHA256) {
			t.Fatalf("expected referenced blob %s retained", e.Final.SHA256)
		}
	}
}

// A stacked child's tree takes its parent's content when the parent turned a
// directory into a link and a link into a directory.
func TestParentChainOverlayReplacesDirectoriesAndLeaves(t *testing.T) {
	fx := newRecoveryFixture(t)
	tree := t.TempDir()
	testutil.FailErr(t, "make directory", os.MkdirAll(filepath.Join(tree, "was-dir"), 0o755))
	writeFile(t, filepath.Join(tree, "was-dir", "nested.txt"), "nested\n")
	testutil.FailErr(t, "make link", os.Symlink("target", filepath.Join(tree, "was-link")))
	view := &adapter.PreparedView{
		Roots: []adapter.PreparedRoot{{RootID: "primary", WorkspacePath: tree}},
		Facts: adapter.AdapterFacts{PreparationKind: adapter.PreparationMaterialized},
	}
	entry := func(rel string, kind layeredfs.EntryKind, replaced bool) checkpoint.ManifestEntry {
		return checkpoint.ManifestEntry{
			Path: layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, Kind: kind, Deleted: kind == layeredfs.EntryAbsent,
			DirectoryReplaced: replaced, Final: layeredfs.ChangeFinalAttr{LinkTarget: "elsewhere", Mode: 0o755},
		}
	}
	testutil.FailErr(t, "overlay parent chain", fx.coord.OverlayParentChainOnMaterializedView(view, []checkpoint.Manifest{{Entries: []checkpoint.ManifestEntry{
		entry("was-dir", layeredfs.EntrySymlink, true),
		entry("was-dir/nested.txt", layeredfs.EntryAbsent, false),
		entry("was-link", layeredfs.EntryDirectory, true),
		entry("was-link/inner", layeredfs.EntrySymlink, false),
	}}}))
	for _, rel := range []string{"was-dir", "was-link/inner"} {
		if got, err := os.Readlink(filepath.Join(tree, filepath.FromSlash(rel))); err != nil || got != "elsewhere" {
			t.Fatalf("%s = %q, %v", rel, got, err)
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
		req.ParentLayers, req.GitInterceptor = parents.Layers, git
		view, err := adp.Prepare(ctx, req)
		if err != nil {
			return nil, err
		}
		if binder, ok := adp.(recovery.PrivateGitBinder); ok {
			if err := binder.BindPrivateGit(view.ViewID, workerID, git); err != nil {
				return nil, err
			}
		}
		return view, nil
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
