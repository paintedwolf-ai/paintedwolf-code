package workerlane_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestAdmitChecksLaneWorkspaceFolders(t *testing.T) {
	ctx := t.Context()
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootsB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirB, IsPrimary: true}}

	t.Run("refreshed_landed_lane_for_A_switches_to_new_lane_for_B", func(t *testing.T) {
		f := newRoundFixture(t)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

		b, err := f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-b"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:        true,
				HasLane:      true,
				LastChange:   workerlane.ChangeLanded,
				LastResultID: "result-1",
				RefreshDone:  true,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		testutil.FailErr(t, "Admit switched lane", err)
		if b.Generation <= prep.BindingGeneration || b.Root == prep.PreparationRef {
			t.Fatalf("Admit reused lane A (%+v) instead of preparing new lane for B (%+v)", prep, b)
		}
	})

	t.Run("zero_edit_lane_for_A_switches_to_new_lane_for_B", func(t *testing.T) {
		f := newRoundFixture(t)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

		b, err := f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-zero-edit-b"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:      true,
				HasLane:    true,
				LastChange: workerlane.ChangeNone,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		testutil.FailErr(t, "Admit zero-edit switch", err)
		if b.Generation <= prep.BindingGeneration || b.Root == prep.PreparationRef {
			t.Fatalf("Admit reused zero-edit lane A (%+v) instead of preparing new lane for B (%+v)", prep, b)
		}
	})

	t.Run("unsettled_lane_for_A_refuses_round_for_B", func(t *testing.T) {
		f := newRoundFixture(t)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

		_, err = f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-unsettled-b"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:        true,
				HasLane:      true,
				LastChange:   workerlane.ChangeNone,
				LastResultID: "result-1",
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		var mismatch *workerlane.WorkspaceMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
			t.Fatalf("Admit(unsettled mismatch) = %v, want WorkspaceMismatchError", err)
		}
		if mismatch.LanePath == "" || mismatch.RequestedPath == "" {
			t.Fatalf("mismatch paths incomplete: %+v", mismatch)
		}
	})

	t.Run("second_folder_mismatch_names_differing_folder", func(t *testing.T) {
		f := newRoundFixture(t)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		dirPrimary := t.TempDir()
		dirSecondA := t.TempDir()
		dirSecondB := t.TempDir()
		laneRoots := []projectroot.RootRef{
			{ID: "r1", Label: "primary", Path: dirPrimary, IsPrimary: true},
			{ID: "r2", Label: "secondary", Path: dirSecondA},
		}
		reqRoots := []projectroot.RootRef{
			{ID: "r1", Label: "primary", Path: dirPrimary, IsPrimary: true},
			{ID: "r2", Label: "secondary", Path: dirSecondB},
		}
		if matched, gotLane, gotReq := workerlane.SameRootSet(laneRoots, reqRoots); matched || gotLane.Path != dirSecondA || gotReq.Path != dirSecondB {
			t.Fatalf("SameRootSet = (%v, %+v, %+v), want (false, %q, %q)", matched, gotLane, gotReq, dirSecondA, dirSecondB)
		}
		testutil.FailErr(t, "record multi-root branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(prep.PreparationRef), workspace.JobMeta{
			SnapshotComplete: true,
			Roots: []workspace.JobMetaRoot{
				{ID: "r1", Label: "primary", Path: dirPrimary, IsPrimary: true},
				{ID: "r2", Label: "secondary", Path: dirSecondA},
			},
		}))

		_, err = f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-second-mismatch"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:        true,
				HasLane:      true,
				LastChange:   workerlane.ChangeNone,
				LastResultID: "result-1",
			},
			Roots:        reqRoots,
			ActiveRootID: "r1",
		})
		var mismatch *workerlane.WorkspaceMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
			t.Fatalf("Admit(second folder mismatch) = %v, want WorkspaceMismatchError", err)
		}
		if mismatch.LanePath != dirSecondA || mismatch.RequestedPath != dirSecondB || mismatch.LaneLabel != "secondary" {
			t.Fatalf("mismatch = %+v, want lane=%q req=%q label=%q", mismatch, dirSecondA, dirSecondB, "secondary")
		}
	})

}

func TestAdmitReviewerViewRebuildsForDifferentRoot(t *testing.T) {
	ctx := t.Context()
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootsB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirB, IsPrimary: true}}

	f := newRoundFixture(t)
	prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
	testutil.FailErr(t, "LatestPreparation", err)
	if !ok {
		t.Fatal("expected prepared lane")
	}
	testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

	b, err := f.lanes.Admit(ctx, workerlane.Request{
		Actor:    f.actor,
		Op:       workerrecords.Op{ID: "admit-review-b"},
		WorkerID: f.workerID,
		Facts: workerlane.Facts{
			Reviewer:          true,
			SubjectCheckpoint: "cp-job-1",
			HasLane:           true,
		},
		Roots:        rootsB,
		ActiveRootID: "r1",
	})
	testutil.FailErr(t, "Admit reviewer switched lane", err)
	if b.Generation <= prep.BindingGeneration || b.Root == prep.PreparationRef {
		t.Fatalf("Admit reused reviewer view A (%+v) instead of rebuilding for B (%+v)", prep, b)
	}
}

func TestAdmitChecksResetAndUnreadableLaneMetadata(t *testing.T) {
	ctx := t.Context()
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootsB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirB, IsPrimary: true}}

	t.Run("reset_after_rejection_without_prior_switches_to_new_lane_for_B", func(t *testing.T) {
		f := newRoundFixture(t)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

		b, err := f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-reset-b"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:        true,
				HasLane:      true,
				LastChange:   workerlane.ChangeRejected,
				LastResultID: "result-1",
				ResetDone:    true,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		testutil.FailErr(t, "Admit reset switch", err)
		if b.Generation <= prep.BindingGeneration || b.Root == prep.PreparationRef {
			t.Fatalf("Admit reused reset lane A (%+v) instead of preparing new lane for B (%+v)", prep, b)
		}
	})

	t.Run("unreadable_lane_metadata_returns_mismatch_error", func(t *testing.T) {
		f := newRoundFixture(t)
		_, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		// No recorded job metadata on prep.PreparationRef: LoadBranchRoots fails.
		_, err = f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-damaged"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:      true,
				HasLane:    true,
				LastChange: workerlane.ChangeLanded,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		// ActionRefresh does not check existing lane metadata; ActionKeep does.
		testutil.FailErr(t, "Admit refresh ignores unreadable old lane", err)

		_, err = f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-damaged-keep"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Write:        true,
				HasLane:      true,
				LastChange:   workerlane.ChangeLanded,
				LastResultID: "result-1",
				RefreshDone:  true,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		var mismatch *workerlane.WorkspaceMismatchError
		if !errors.As(err, &mismatch) || mismatch.Err == nil {
			t.Fatalf("Admit(unreadable metadata) = %v, want WorkspaceMismatchError with Err", err)
		}
	})
}
