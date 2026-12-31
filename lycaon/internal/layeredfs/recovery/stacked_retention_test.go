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
		Releaser:           fx.mountedAdp,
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

	verifyCalled := false
	verify := func(m checkpoint.Manifest) error {
		verifyCalled = true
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
	pubRes2, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-evict-2"})
	testutil.FailErr(t, "pub.Publish cp-evict-2 failed", err)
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
	if !verifyCalled {
		t.Fatal("expected verify callback to be invoked by EvictDisposableWorkingMaterial")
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
	for _, m := range []checkpoint.Manifest{pubRes.Manifest, pubRes2.Manifest} {
		for _, e := range m.Entries {
			if e.Final.SHA256 != "" && !slices.Contains(gcRep.RetainedBlobs, e.Final.SHA256) {
				t.Fatalf("expected referenced blob %s from %s retained", e.Final.SHA256, m.CheckpointID)
			}
		}
	}
	gotCP2, err := fx.cpStore.ReadEntryContent("cp-evict-2", qpApp)
	testutil.FailErr(t, "ReadEntryContent cp-evict-2 after GC", err)
	if string(gotCP2) != "package main // evict-v2-unsealed\n" {
		t.Fatalf("cp-evict-2 app.go after GC = %q, want %q", string(gotCP2), "package main // evict-v2-unsealed\n")
	}
}

func TestPrepareStackedWorkerViewReleasesOnlyOwnGitLeaseWhenAcquireClaimFails(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	req := fx.prepareRequest("view-parent-lease")
	req.WorkerID, req.GitInterceptor = "worker-parent-lease", fx.gitMgr
	view, err := fx.mountedAdp.Prepare(ctx, req)
	testutil.FailErr(t, "prepare parent view", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, view.ViewID) }()

	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // parent-git\n"), 0o644)
	testutil.FailErr(t, "write app.go", err)
	commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, view.ViewID), "feat-parent", "app.go")
	cpGit, err := fx.gitMgr.CaptureCheckpointGitState(ctx, view.ViewID, "cp-parent-lease")
	testutil.FailErr(t, "CaptureCheckpointGitState", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             view.Core,
		Store:            fx.cpStore,
		WorkerID:         "worker-parent-lease",
		TaskID:           "t-parent",
		ProjectID:        "p-parent",
		SourceGeneration: "g-parent",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-parent-lease", cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{
		CheckpointID: "cp-parent-lease",
		PrivateGit: checkpoint.PrivateGitSnapshot{
			HeadRef:         cpGit.HeadSymbolic,
			Refs:            cpGit.Refs,
			RetainedObjects: cpGit.Artifact.ReachableOIDs,
		},
	})
	testutil.FailErr(t, "Publish parent", err)

	// Retain a separate lease for an unrelated stacked child; failing child-2 must not touch it.
	otherLease, err := fx.gitMgr.Store().RetainForStackedChild("other-child", "cp-parent-lease", cpGit.Artifact.ReachableOIDs)
	testutil.FailErr(t, "RetainForStackedChild other", err)
	defer func() { _ = fx.gitMgr.Store().ReleaseLease(otherLease) }()
	leasesBefore := fx.gitMgr.Store().ActiveLeases()

	// Make AcquireClaim fail by blocking writes to the directory that holds the claims.
	claimsDir := filepath.Join(fx.baseDir, "recovery", "retention")
	testutil.FailErr(t, "chmod claims dir 0500", os.Chmod(claimsDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(claimsDir, 0o700) })

	_, err = fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
		ChildWorkerID:      "failing-child",
		ChildViewID:        "view-failing-child",
		ParentCheckpointID: "cp-parent-lease",
		AdapterID:          fx.mountedAdp.ID(),
		Prepare:            prepareStackedOver(fx.mountedAdp, fx.prepareRequest("view-failing-child"), "failing-child", fx.gitMgr),
		Releaser:           fx.mountedAdp,
	})
	if err == nil {
		t.Fatal("expected PrepareStackedWorkerView to fail when AcquireClaim cannot write")
	}

	if got := fx.gitMgr.Store().ActiveLeases(); got != leasesBefore {
		t.Fatalf("ActiveLeases after failed AcquireClaim = %d, want %d (own lease must be released, other child lease kept)", got, leasesBefore)
	}
	if _, statErr := os.Stat(filepath.Join(fx.gitMgr.Store().RootDir(), "leases", otherLease+".json")); statErr != nil {
		t.Fatalf("unrelated child lease %s was disturbed: %v", otherLease, statErr)
	}
}

// publishParentWithBrokenHead publishes a parent whose Git objects a child retains but whose HEAD Git
// refuses, so a child fails after its view was prepared.
func publishParentWithBrokenHead(t *testing.T, fx *recoveryFixture, checkpointID string) {
	t.Helper()
	req := fx.prepareRequest("view-" + checkpointID)
	req.WorkerID, req.GitInterceptor = "worker-parent", fx.gitMgr
	view, err := fx.mountedAdp.Prepare(t.Context(), req)
	testutil.FailErr(t, "prepare parent view", err)
	t.Cleanup(func() { _, _ = fx.mountedAdp.Release(context.Background(), view.ViewID) })
	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // parent\n"), 0o644)
	testutil.FailErr(t, "write app.go", err)
	commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, view.ViewID), "feat-parent", "app.go")
	state, err := fx.gitMgr.CaptureCheckpointGitState(t.Context(), view.ViewID, checkpointID)
	testutil.FailErr(t, "capture parent Git", err)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: view.Core, Store: fx.cpStore, WorkerID: "worker-parent", TaskID: "task", ProjectID: "project", SourceGeneration: "gen-1",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "publisher", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: checkpointID, PrivateGit: checkpoint.PrivateGitSnapshot{
		HeadRef: "refs/heads/invalid..branch", RetainedObjects: state.Artifact.ReachableOIDs,
	}})
	testutil.FailErr(t, "publish parent", err)
}

func holdsParents(t *testing.T, coord *recovery.Coordinator, workerID string) bool {
	t.Helper()
	claims, err := coord.ListClaims()
	testutil.FailErr(t, "list claims", err)
	return slices.ContainsFunc(claims, func(claim recovery.RetentionClaim) bool {
		return claim.Kind == recovery.ClaimStackedChild && claim.WorkerID == workerID
	})
}

// A child view that could not be released still reads its parents, so their claim and Git lease stay
// until a later settlement released the view and the child's result is given up.
func TestAnAbandonedStackedViewKeepsItsParentsUntilItIsSettled(t *testing.T) {
	for _, stays := range []string{"view", "Git"} {
		t.Run(stays, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			publishParentWithBrokenHead(t, fx, "cp-parent")
			before := fx.gitMgr.Store().ActiveLeases()
			leases := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
			t.Cleanup(func() { _ = os.Chmod(leases, 0o700) })
			var releaser recovery.ViewReleaser = &blocksGitLeasesOnRelease{Adapter: fx.mountedAdp, leases: leases}
			if stays == "view" {
				releaser = &releaseTrackingAdapter{Adapter: fx.mountedAdp, releaseErr: errors.New("mount in use")}
			}
			const child, childView = "worker-child", "view-child"
			if _, err := fx.coord.PrepareStackedWorkerView(t.Context(), recovery.StackedViewRequest{
				ChildWorkerID: child, ChildViewID: childView, TaskID: "task", ProjectID: "project",
				ParentCheckpointID: "cp-parent", AdapterID: fx.mountedAdp.ID(), Releaser: releaser,
				Prepare: prepareStackedOver(fx.mountedAdp, fx.prepareRequest(childView), child, fx.gitMgr),
			}); err == nil {
				t.Fatal("a child whose Git could not be restored was prepared")
			}
			if !holdsParents(t, fx.coord, child) {
				t.Fatal("the parents of a view that was not released are no longer claimed")
			}

			testutil.FailErr(t, "restore leases", os.Chmod(leases, 0o700))
			if stays == "view" {
				_, err := fx.mountedAdp.Release(t.Context(), childView)
				testutil.FailErr(t, "disconnect the view that stayed", err)
			}
			if report := fx.coord.RecoverWorkerRuntime(t.Context(), child); !report.HadRuntime || !report.Deletable() {
				t.Fatalf("settlement did not find the view: %+v", report)
			}
			if got := fx.gitMgr.Store().ActiveLeases(); got != before+1 {
				t.Fatalf("%d Git leases after settlement, want the parents' lease over %d", got, before)
			}
			proof, err := fx.coord.ProveWorkerRelease(t.Context(), child, nil)
			testutil.FailErr(t, "prove the release", err)
			testutil.FailErr(t, "give up the child", fx.coord.ReleaseWorkerResult(proof))
			if got := fx.gitMgr.Store().ActiveLeases(); got != before || holdsParents(t, fx.coord, child) {
				t.Fatalf("%d Git leases after the child is gone, want %d without a claim on its parents", got, before)
			}
		})
	}
}

// Prepare can fail after its own rollback left the view behind.
func TestAFailedStackedPreparationKeepsTheParentsOfAViewLeftBehind(t *testing.T) {
	fx := newRecoveryFixture(t)
	publishParentWithBrokenHead(t, fx, "cp-parent")
	const child, childView = "worker-child", "view-child"
	if _, err := fx.coord.PrepareStackedWorkerView(t.Context(), recovery.StackedViewRequest{
		ChildWorkerID: child, ChildViewID: childView, TaskID: "task", ProjectID: "project",
		ParentCheckpointID: "cp-parent", AdapterID: fx.mountedAdp.ID(), Releaser: fx.mountedAdp,
		Prepare: func(context.Context, recovery.StackedParents) (*adapter.PreparedView, error) {
			return nil, errors.Join(errors.New("mount in use"), fx.coord.AcquireClaim(recovery.RetentionClaim{
				ClaimID: "claim-unsettled-" + childView, Kind: recovery.ClaimUnresolvedSettlement, HolderID: child, WorkerID: child, ViewID: childView,
			}))
		},
	}); err == nil {
		t.Fatal("a failed preparation succeeded")
	}
	if !holdsParents(t, fx.coord, child) {
		t.Fatal("the parents of a view left behind are no longer claimed")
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
