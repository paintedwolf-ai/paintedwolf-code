package recovery_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Invariant I34: landed is a recorded fact for the target, not inferred from
// current target file contents. When a parent result lands and a person
// restores, deletes, or recreates any of its files, landing a stacked child
// that only changes another file leaves all of those person edits intact.
// A landing record made for a different target does not count.
func TestI34LandedAncestorIsRecordedFactPerTarget(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	// Seed trunk with files to modify and delete.
	testutil.FailErr(t, "write app.go", os.WriteFile(filepath.Join(fx.trunkDir, "app.go"), []byte("package main\n// original\n"), 0o644))
	testutil.FailErr(t, "write remove_me.txt", os.WriteFile(filepath.Join(fx.trunkDir, "remove_me.txt"), []byte("remove original\n"), 0o644))
	testutil.FailErr(t, "write other.go", os.WriteFile(filepath.Join(fx.trunkDir, "other.go"), []byte("package main\n// other original\n"), 0o644))

	// Parent modifies app.go, creates created.txt, and deletes remove_me.txt.
	parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-parent-i34"))
	testutil.FailErr(t, "prepare parent", err)
	_, err = parentView.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main\n// parent\n"), 0o644)
	testutil.FailErr(t, "parent write app.go", err)
	_, err = parentView.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "created.txt"}, []byte("parent created\n"), 0o644)
	testutil.FailErr(t, "parent create created.txt", err)
	testutil.FailErr(t, "parent delete remove_me.txt", parentView.Core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "remove_me.txt"}, false))

	parentPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: parentView.Core, Store: fx.cpStore, WorkerID: "worker-parent", TaskID: "task-parent", ProjectID: "proj-i34",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "new parent publisher", err)
	_, err = parentPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-parent-i34", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish parent", err)

	// Child stacks on parent and only modifies other.go.
	childSess, err := fx.coord.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
		ChildWorkerID: "worker-child", ChildViewID: "view-child-i34", TaskID: "task-child", ProjectID: "proj-i34",
		ParentCheckpointID: "cp-parent-i34", AdapterID: fx.mountedAdp.ID(),
		Prepare: func(c context.Context, parents recovery.StackedParents) (*adapter.PreparedView, error) {
			req := fx.prepareRequest("view-child-i34")
			req.ParentLayers = parents.Layers
			return fx.mountedAdp.Prepare(c, req)
		},
	})
	testutil.FailErr(t, "prepare stacked child", err)
	_, err = childSess.PreparedView.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "other.go"}, []byte("package main\n// child\n"), 0o644)
	testutil.FailErr(t, "child write other.go", err)

	childPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: childSess.PreparedView.Core, Store: fx.cpStore, WorkerID: "worker-child", TaskID: "task-child", ProjectID: "proj-i34",
		SelectedRoots:     []layeredfs.RootSpec{{ID: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		ParentCheckpoints: []string{"cp-parent-i34"},
	})
	testutil.FailErr(t, "new child publisher", err)
	_, err = childPub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-child-i34", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish child", err)

	// Land parent on targetA.
	targetA := filepath.Join(fx.baseDir, "target-a")
	copyDirForTest(t, fx.trunkDir, targetA)
	promoterA, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: fx.cpStore, TargetRoots: map[string]string{"primary": targetA}, PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "new promoterA", err)
	prevParent, err := promoterA.Preview(ctx, checkpoint.PreviewRequest{CheckpointID: "cp-parent-i34"})
	testutil.FailErr(t, "preview parent", err)
	parentTxn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx-parent"), ID: "parent"})
	testutil.FailErr(t, "begin parent tx", err)
	_, err = parentTxn.ApplyCheckpoint(ctx, promoterA, checkpoint.ApplyRequest{TransactionID: "tx-cp-parent-i34", Preview: prevParent})
	testutil.FailErr(t, "apply parent", err)
	testutil.FailErr(t, "commit parent", parentTxn.Commit())

	// Person reverts all three of parent's changes on targetA:
	// 1) restores app.go to original content
	// 2) deletes created.txt
	// 3) recreates remove_me.txt
	testutil.FailErr(t, "person restore app.go", os.WriteFile(filepath.Join(targetA, "app.go"), []byte("package main\n// original\n"), 0o644))
	testutil.FailErr(t, "person delete created.txt", os.Remove(filepath.Join(targetA, "created.txt")))
	testutil.FailErr(t, "person recreate remove_me.txt", os.WriteFile(filepath.Join(targetA, "remove_me.txt"), []byte("person recreated\n"), 0o644))

	// Child promotes to targetA: parent is already recorded as landed on targetA,
	// so all three person reverts must remain intact and only other.go changes.
	planA, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-i34",
		TargetRoots:       map[string]string{"primary": targetA},
		Promoter:          promoterA,
	})
	testutil.FailErr(t, "resolve child plan on targetA", err)
	if !slices.Equal(planA.LandedAncestors, []string{"cp-parent-i34"}) || len(planA.UnlandedAncestors) != 0 {
		t.Fatalf("targetA landed=%v unlanded=%v, want landed=[cp-parent-i34] unlanded=[]", planA.LandedAncestors, planA.UnlandedAncestors)
	}
	testutil.FailErr(t, "promote child on targetA", promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-i34",
		TargetRoots:       map[string]string{"primary": targetA},
		Promoter:          promoterA,
		TransactionID:     "tx-child-a",
	}))

	gotApp, err := os.ReadFile(filepath.Join(targetA, "app.go"))
	testutil.FailErr(t, "read targetA app.go", err)
	if string(gotApp) != "package main\n// original\n" {
		t.Fatalf("targetA app.go = %q, want restored original", gotApp)
	}
	if _, err := os.Stat(filepath.Join(targetA, "created.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("targetA created.txt reappeared: err=%v", err)
	}
	gotRecreated, err := os.ReadFile(filepath.Join(targetA, "remove_me.txt"))
	testutil.FailErr(t, "read targetA remove_me.txt", err)
	if string(gotRecreated) != "person recreated\n" {
		t.Fatalf("targetA remove_me.txt = %q, want person recreated", gotRecreated)
	}
	gotOther, err := os.ReadFile(filepath.Join(targetA, "other.go"))
	testutil.FailErr(t, "read targetA other.go", err)
	if string(gotOther) != "package main\n// child\n" {
		t.Fatalf("targetA other.go = %q, want child edit", gotOther)
	}

	// A landing record made for targetA must NOT count for a different targetB.
	targetB := filepath.Join(fx.baseDir, "target-b")
	copyDirForTest(t, fx.trunkDir, targetB)
	promoterB, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: fx.cpStore, TargetRoots: map[string]string{"primary": targetB}, PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "new promoterB", err)
	planB, err := fx.coord.ResolveStackedPromotionPlan(ctx, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-child-i34",
		TargetRoots:       map[string]string{"primary": targetB},
		Promoter:          promoterB,
	})
	testutil.FailErr(t, "resolve child plan on targetB", err)
	if len(planB.LandedAncestors) != 0 || !slices.Equal(planB.UnlandedAncestors, []string{"cp-parent-i34"}) {
		t.Fatalf("targetB landed=%v unlanded=%v, want landed=[] unlanded=[cp-parent-i34]", planB.LandedAncestors, planB.UnlandedAncestors)
	}
}

// Rebuilt workspaces (both mounted and materialized) must measure the next
// round from the lane's starting point rather than from an intermediate parent
// checkpoint, and eviction/recovery must treat all changes sealed in the lane's
// composed chain as saved.
func TestRebuiltWorkspacePreservesChainedRoundsAndSealsSavedWork(t *testing.T) {
	for _, tc := range []struct {
		name         string
		materialized bool
	}{
		{name: "mounted", materialized: false},
		{name: "materialized", materialized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			ctx := t.Context()

			var adp adapter.Adapter = fx.mountedAdp
			if tc.materialized {
				adp = adapter.NewEagerCopyAdapter()
			}
			view1, err := adp.Prepare(ctx, fx.prepareRequest("view-chain-1"))
			testutil.FailErr(t, "prepare view1", err)
			testutil.FailErr(t, "adopt view1", fx.coord.AdoptRecordedView(recovery.RecordedView{
				WorkerID: "worker-chain", ViewID: view1.ViewID, TaskID: "task-chain", ProjectID: "proj-chain",
				AdapterID: adp.ID(), Mounted: !tc.materialized, BackingDir: view1.BackingDir, RuntimeViewDir: view1.RuntimeViewDir,
			}))

			pub1, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				Core: view1.Core, Store: fx.cpStore, WorkerID: "worker-chain", TaskID: "task-chain", ProjectID: "proj-chain",
				SelectedRoots: []layeredfs.RootSpec{{ID: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			})
			testutil.FailErr(t, "new pub1", err)

			// Round 1: create a.txt -> cp1.
			_, err = view1.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("from-r1\n"), 0o644)
			testutil.FailErr(t, "write a.txt", err)
			_, err = pub1.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp1", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish cp1", err)
			testutil.FailErr(t, "record cp1", fx.coord.RecordTransition("worker-chain", view1.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp1", "publish", nil, false))

			// Round 2: create b.txt -> cp2 (parent cp1).
			_, err = view1.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("from-r2\n"), 0o644)
			testutil.FailErr(t, "write b.txt", err)
			_, err = pub1.Publish(ctx, checkpoint.PublishRequest{
				CheckpointID: "cp2", ParentCheckpointID: "cp1", Trigger: checkpoint.TriggerWorkerCompletion,
			})
			testutil.FailErr(t, "publish cp2", err)
			testutil.FailErr(t, "record cp2", fx.coord.RecordTransition("worker-chain", view1.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp2", "publish", nil, false))

			// Saved work across cp1 + cp2 must NOT be reported as unsealed during eviction.
			evictRep, err := fx.coord.EvictDisposableWorkingMaterial(ctx, "worker-chain", view1.ViewID, view1.BackingDir)
			testutil.FailErr(t, "evict after chained cp2", err)
			if evictRep == nil {
				t.Fatal("expected eviction report")
			}

			// Release view1 cleanly, then recover workspace from cp2 into a new view.
			_, err = adp.Release(ctx, view1.ViewID)
			testutil.FailErr(t, "release view1", err)
			testutil.FailErr(t, "forget view1", fx.coord.ForgetReleasedView("worker-chain", view1.ViewID))
			recRes, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
				WorkerID: "worker-chain", NewViewID: "view-chain-2",
				Adapter: adp, PrepareReq: fx.prepareRequest("view-chain-2"),
			})
			testutil.FailErr(t, "recover view from cp2", err)
			if recRes.QuarantinedWork != nil {
				t.Fatalf("unexpected quarantined work for sealed chain: %+v", recRes.QuarantinedWork)
			}
			view2 := recRes.PreparedView

			// Verify both cp1 (a.txt) and cp2 (b.txt) exist in the rebuilt view.
			gotA, err := view2.Core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"})
			testutil.FailErr(t, "read a.txt from rebuilt view", err)
			if string(gotA) != "from-r1\n" {
				t.Fatalf("rebuilt view a.txt = %q, want from-r1", gotA)
			}
			gotB, err := view2.Core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"})
			testutil.FailErr(t, "read b.txt from rebuilt view", err)
			if string(gotB) != "from-r2\n" {
				t.Fatalf("rebuilt view b.txt = %q, want from-r2", gotB)
			}
			if tc.materialized {
				diskA, err := os.ReadFile(filepath.Join(view2.Roots[0].WorkspacePath, "a.txt"))
				testutil.FailErr(t, "read materialized disk a.txt", err)
				if string(diskA) != "from-r1\n" {
					t.Fatalf("materialized disk a.txt = %q, want from-r1", diskA)
				}
			}

			// Round 3 on rebuilt view: create c.txt -> publish cp3 (parent cp2).
			// cp3 must NOT revert/delete a.txt!
			pub2, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				Core: view2.Core, Store: fx.cpStore, WorkerID: "worker-chain", TaskID: "task-chain", ProjectID: "proj-chain",
				SelectedRoots: []layeredfs.RootSpec{{ID: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			})
			testutil.FailErr(t, "new pub2", err)
			_, err = view2.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "c.txt"}, []byte("from-r3\n"), 0o644)
			testutil.FailErr(t, "write c.txt", err)
			res3, err := pub2.Publish(ctx, checkpoint.PublishRequest{
				CheckpointID: "cp3", ParentCheckpointID: "cp2", Trigger: checkpoint.TriggerWorkerCompletion,
			})
			testutil.FailErr(t, "publish cp3", err)
			if len(res3.Manifest.Entries) != 1 || res3.Manifest.Entries[0].Path.Rel != "c.txt" {
				t.Fatalf("cp3 entries = %+v, want only [c.txt]", res3.Manifest.Entries)
			}

			// Promote cp3 to a target and verify a.txt, b.txt, and c.txt all land.
			target := filepath.Join(fx.baseDir, "target-chain")
			copyDirForTest(t, fx.trunkDir, target)
			promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
				Store: fx.cpStore, TargetRoots: map[string]string{"primary": target}, PrimaryRoot: "primary",
			})
			testutil.FailErr(t, "new promoter", err)
			testutil.FailErr(t, "promote cp3", promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
				ChildCheckpointID: "cp3", TargetRoots: map[string]string{"primary": target}, Promoter: promoter,
			}))
			for _, want := range []struct{ name, body string }{
				{"a.txt", "from-r1\n"},
				{"b.txt", "from-r2\n"},
				{"c.txt", "from-r3\n"},
			} {
				got, err := os.ReadFile(filepath.Join(target, want.name))
				testutil.FailErr(t, "read target "+want.name, err)
				if string(got) != want.body {
					t.Fatalf("target %s = %q, want %q", want.name, got, want.body)
				}
			}
		})
	}
}
