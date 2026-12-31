//go:build linux || darwin

package recovery_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStackedPreviewAfterKindTransitionRestoredOnTrunk(t *testing.T) {
	t.Run("symlink_replaced_by_file_same_symlink_restored", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		testutil.FailErr(t, "create base symlink", os.Symlink("target-a", filepath.Join(fx.trunkDir, "entry")))

		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "entry"}
		parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent-link"))
		testutil.FailErr(t, "prepare parent view", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, parentView.ViewID) }()

		testutil.FailErr(t, "unlink symlink in parent", parentView.Core.Unlink(qp, false))
		_, err = parentView.Core.WriteFile(qp, []byte("regular-from-parent\n"), 0o644)
		testutil.FailErr(t, "write regular file in parent", err)

		publishAndLandKindParent(t, fx, parentView.Core, qp, "cp-parent-link", "cp-child-link")

		// Person restores the original symlink on trunk.
		testutil.FailErr(t, "remove landed regular file", os.Remove(filepath.Join(fx.trunkDir, "entry")))
		testutil.FailErr(t, "restore original symlink", os.Symlink("target-a", filepath.Join(fx.trunkDir, "entry")))

		promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
			Store:       fx.cpStore,
			TargetRoots: map[string]string{"primary": fx.trunkDir},
			PrimaryRoot: "primary",
		})
		testutil.FailErr(t, "new promoter", err)
		plan, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
			ChildCheckpointID: "cp-child-link",
			TargetRoots:       map[string]string{"primary": fx.trunkDir},
			Promoter:          promoter,
		})
		testutil.FailErr(t, "resolve stacked plan", err)
		if !slices.Equal(plan.UnlandedAncestors, []string{"cp-parent-link"}) || len(plan.LandedAncestors) != 0 {
			t.Fatalf("restoring original symlink should mark parent undone: landed=%v unlanded=%v", plan.LandedAncestors, plan.UnlandedAncestors)
		}
	})

	t.Run("symlink_replaced_by_file_different_symlink_not_undone", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		testutil.FailErr(t, "create base symlink", os.Symlink("target-a", filepath.Join(fx.trunkDir, "entry")))

		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "entry"}
		parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent-difflink"))
		testutil.FailErr(t, "prepare parent view", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, parentView.ViewID) }()

		testutil.FailErr(t, "unlink symlink in parent", parentView.Core.Unlink(qp, false))
		_, err = parentView.Core.WriteFile(qp, []byte("regular-from-parent\n"), 0o644)
		testutil.FailErr(t, "write regular file in parent", err)

		publishAndLandKindParent(t, fx, parentView.Core, qp, "cp-parent-difflink", "cp-child-difflink")

		// Person replaces with a different symlink target.
		testutil.FailErr(t, "remove landed regular file", os.Remove(filepath.Join(fx.trunkDir, "entry")))
		testutil.FailErr(t, "write different symlink", os.Symlink("target-b", filepath.Join(fx.trunkDir, "entry")))

		promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
			Store:       fx.cpStore,
			TargetRoots: map[string]string{"primary": fx.trunkDir},
			PrimaryRoot: "primary",
		})
		testutil.FailErr(t, "new promoter", err)
		plan, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
			ChildCheckpointID: "cp-child-difflink",
			TargetRoots:       map[string]string{"primary": fx.trunkDir},
			Promoter:          promoter,
		})
		testutil.FailErr(t, "resolve stacked plan", err)
		if !slices.Equal(plan.LandedAncestors, []string{"cp-parent-difflink"}) || len(plan.UnlandedAncestors) != 0 {
			t.Fatalf("different symlink target must not mark parent undone: landed=%v unlanded=%v", plan.LandedAncestors, plan.UnlandedAncestors)
		}
	})

	t.Run("file_replaced_by_symlink_same_file_restored", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		origBody := []byte("original-regular-body\n")
		testutil.FailErr(t, "create base file", os.WriteFile(filepath.Join(fx.trunkDir, "doc.txt"), origBody, 0o644))

		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "doc.txt"}
		parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent-file"))
		testutil.FailErr(t, "prepare parent view", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, parentView.ViewID) }()

		testutil.FailErr(t, "unlink regular file in parent", parentView.Core.Unlink(qp, false))
		_, err = parentView.Core.Symlink("elsewhere", qp)
		testutil.FailErr(t, "create symlink in parent", err)

		publishAndLandKindParent(t, fx, parentView.Core, qp, "cp-parent-file", "cp-child-file")

		// Person restores the original regular file on trunk.
		testutil.FailErr(t, "remove landed symlink", os.Remove(filepath.Join(fx.trunkDir, "doc.txt")))
		testutil.FailErr(t, "restore original file", os.WriteFile(filepath.Join(fx.trunkDir, "doc.txt"), origBody, 0o644))

		promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
			Store:       fx.cpStore,
			TargetRoots: map[string]string{"primary": fx.trunkDir},
			PrimaryRoot: "primary",
		})
		testutil.FailErr(t, "new promoter", err)
		plan, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
			ChildCheckpointID: "cp-child-file",
			TargetRoots:       map[string]string{"primary": fx.trunkDir},
			Promoter:          promoter,
		})
		testutil.FailErr(t, "resolve stacked plan", err)
		if !slices.Equal(plan.UnlandedAncestors, []string{"cp-parent-file"}) || len(plan.LandedAncestors) != 0 {
			t.Fatalf("restoring original file should mark parent undone: landed=%v unlanded=%v", plan.LandedAncestors, plan.UnlandedAncestors)
		}
	})
}

func publishAndLandKindParent(t *testing.T, fx *recoveryFixture, parentCore *layeredfs.Core, qp layeredfs.QualifiedPath, parentCP, childCP string) {
	t.Helper()
	ctx := t.Context()

	parentPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             parentCore,
		Store:            fx.cpStore,
		WorkerID:         "worker-parent",
		TaskID:           "task-kind",
		ProjectID:        "proj-kind",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-parent", cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "new parent publisher", err)
	_, err = parentPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: parentCP})
	testutil.FailErr(t, "publish parent", err)

	stackedSess, err := fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
		ChildWorkerID:      "worker-child",
		ChildViewID:        "view-" + childCP,
		TaskID:             "task-kind",
		ProjectID:          "proj-kind",
		ParentCheckpointID: parentCP,
		AdapterID:          fx.mountedAdp.ID(),
		Prepare:            prepareStackedOver(fx.mountedAdp, fx.prepareRequest("view-"+childCP), "worker-child", fx.gitMgr),
		Releaser:           fx.mountedAdp,
	})
	testutil.FailErr(t, "prepare stacked child view", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, stackedSess.ChildViewID) }()

	_, err = stackedSess.PreparedView.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "child_note.txt"}, []byte("child\n"), 0o644)
	testutil.FailErr(t, "write child note", err)

	childPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:              stackedSess.PreparedView.Core,
		Store:             fx.cpStore,
		WorkerID:          "worker-child",
		TaskID:            "task-kind",
		ProjectID:         "proj-kind",
		SourceGeneration:  "gen-1",
		SelectedRoots:     []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		ParentCheckpoints: stackedSess.Parents.CheckpointIDs,
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, "worker-child", cpID, blobs, gitObjs, stackedSess.Parents.CheckpointIDs)
			},
		},
	})
	testutil.FailErr(t, "new child publisher", err)
	_, err = childPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: childCP})
	testutil.FailErr(t, "publish child", err)

	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store:       fx.cpStore,
		TargetRoots: map[string]string{"primary": fx.trunkDir},
		PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "new promoter", err)
	prevParent, err := promoter.Preview(ctx, checkpoint.PreviewRequest{
		CheckpointID: parentCP,
		Resolutions: map[layeredfs.QualifiedPath]checkpoint.ConflictResolution{
			qp: {Choice: checkpoint.ResolutionApplyWorker},
		},
	})
	testutil.FailErr(t, "preview parent", err)
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "land-" + parentCP})
	testutil.FailErr(t, "begin transaction", err)
	_, err = txn.ApplyCheckpoint(ctx, promoter, checkpoint.ApplyRequest{TransactionID: "tx-" + parentCP, Preview: prevParent})
	testutil.FailErr(t, "apply parent", err)
	testutil.FailErr(t, "commit parent", txn.Commit())
	rec, landed, err := fx.cpStore.LoadPromotionRecord("tx-" + parentCP)
	if err != nil || !landed || rec.State != checkpoint.PromotionStateApplied {
		t.Fatalf("parent promotion: record=%+v landed=%v err=%v", rec, landed, err)
	}
}
