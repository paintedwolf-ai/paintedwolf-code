package workerlane_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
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
				LastResultID: "result-1",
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
				Write:   true,
				HasLane: true,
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
				BuildFrom:    "cp-1",
				LastResultID: "result-1",
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		var mismatch *workerlane.WorkspaceMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
			t.Fatalf("Admit(unsettled mismatch) = %v, want WorkspaceMismatchError", err)
		}
		if mismatch.LaneRoot.Path == "" || mismatch.RequestedPath == "" {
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
		dirSecondB := dirSecondA + " "
		testutil.FailErr(t, "create distinct folder", os.Mkdir(dirSecondB, 0o700))
		t.Cleanup(func() { testutil.FailErr(t, "remove distinct folder", os.Remove(dirSecondB)) })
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
				BuildFrom:    "cp-1",
				LastResultID: "result-1",
			},
			Roots:        reqRoots,
			ActiveRootID: "r1",
		})
		var mismatch *workerlane.WorkspaceMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
			t.Fatalf("Admit(second folder mismatch) = %v, want WorkspaceMismatchError", err)
		}
		if mismatch.LaneRoot.Path != dirSecondA || mismatch.RequestedPath != dirSecondB || mismatch.LaneRoot.Label != "secondary" {
			t.Fatalf("mismatch = %+v, want lane=%q req=%q label=%q", mismatch, dirSecondA, dirSecondB, "secondary")
		}
	})

}

func TestAdmitReviewerViewFollowsSubjectFolders(t *testing.T) {
	ctx := t.Context()
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootsB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirB, IsPrimary: true}}
	rootsAJSON, err := json.Marshal([]api.WorkerJobRoot{{ID: "r1", Label: "repo", Path: dirA, IsPrimary: true}})
	testutil.FailErr(t, "marshal rootsA", err)

	seedSubject := func(t *testing.T, f *roundFixture) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, scope_json, workspace_roots_json, prompt, brief, created_at)
			VALUES ('job-subject', ?, 'coord', 'implementer', 'running', '{"mode":"write"}', ?, 'p', 'b', '2026-01-01T00:00:00Z')`,
			testdbseed.DefaultProjectID, string(rootsAJSON))
		testutil.FailErr(t, "insert subject job", err)
		wSub, err := f.records.CreateWorker(ctx, f.actor, workerrecords.Op{ID: "w-sub"}, workerrecords.WorkerSpec{Name: "subj", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
		testutil.FailErr(t, "create subject worker", err)
		_, err = f.records.AdmitRound(ctx, f.actor, workerrecords.Op{ID: "r-sub"}, wSub.WorkerID, workerrecords.RoundSpec{JobID: "job-subject", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit subject round", err)
		_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = 'job-subject'`)
		testutil.FailErr(t, "complete subject job", err)
		_, err = f.db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-subject', 'job-subject', 'complete', '2026-01-01T00:01:00Z')`)
		testutil.FailErr(t, "insert subject result", err)
		_, err = f.db.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = 'cp-subject-a' WHERE job_id = 'job-subject'`)
		testutil.FailErr(t, "settle subject round", err)
	}

	t.Run("keeps_existing_view_in_subject_folders_when_chat_moved", func(t *testing.T) {
		f := newRoundFixture(t)
		seedSubject(t, f)
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
		testutil.FailErr(t, "LatestPreparation", err)
		if !ok {
			t.Fatal("expected prepared lane")
		}
		testbaseline.RecordBranch(t, "r1", dirA, prep.PreparationRef)

		b, err := f.lanes.Admit(ctx, workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-review-keep-a"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Reviewer:          true,
				SubjectCheckpoint: "cp-subject-a",
				HasLane:           true,
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		})
		testutil.FailErr(t, "Admit reviewer kept subject view", err)
		if b.Root != prep.PreparationRef || b.Generation != prep.BindingGeneration {
			t.Fatalf("Admit rebuilt reviewer view (%+v) instead of keeping subject view (%+v)", b, prep)
		}
	})

	t.Run("errors_when_subject_folders_are_gone", func(t *testing.T) {
		f := newRoundFixture(t)
		goneDir := t.TempDir()
		goneJSON, err := json.Marshal([]api.WorkerJobRoot{{ID: "r1", Label: "repo", Path: goneDir, IsPrimary: true}})
		testutil.FailErr(t, "marshal gone", err)
		_, err = f.db.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, scope_json, workspace_roots_json, prompt, brief, created_at)
			VALUES ('job-gone', ?, 'coord', 'implementer', 'running', '{"mode":"write"}', ?, 'p', 'b', '2026-01-01T00:00:00Z')`,
			testdbseed.DefaultProjectID, string(goneJSON))
		testutil.FailErr(t, "insert gone job", err)
		wSub, err := f.records.CreateWorker(ctx, f.actor, workerrecords.Op{ID: "w-gone"}, workerrecords.WorkerSpec{Name: "gone", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
		testutil.FailErr(t, "create gone worker", err)
		_, err = f.records.AdmitRound(ctx, f.actor, workerrecords.Op{ID: "r-gone"}, wSub.WorkerID, workerrecords.RoundSpec{JobID: "job-gone", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit gone round", err)
		_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = 'job-gone'`)
		testutil.FailErr(t, "complete gone job", err)
		_, err = f.db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-gone', 'job-gone', 'complete', '2026-01-01T00:01:00Z')`)
		testutil.FailErr(t, "insert gone result", err)
		_, err = f.db.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = 'cp-gone' WHERE job_id = 'job-gone'`)
		testutil.FailErr(t, "settle gone round", err)
		testutil.FailErr(t, "remove subject folder", os.RemoveAll(goneDir))

		req := workerlane.Request{
			Actor:    f.actor,
			Op:       workerrecords.Op{ID: "admit-review-gone"},
			WorkerID: f.workerID,
			Facts: workerlane.Facts{
				Reviewer:          true,
				SubjectCheckpoint: "cp-gone",
			},
			Roots:        rootsB,
			ActiveRootID: "r1",
		}
		_, err = f.lanes.Admit(ctx, req)
		var missing *os.PathError
		if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &missing) || missing.Path != goneDir {
			t.Fatalf("Admit(review of gone folder) = %v, want error naming gone folders", err)
		}
		testutil.FailErr(t, "replace subject folder with file", os.WriteFile(goneDir, []byte("replacement"), 0o600))
		if _, err := f.lanes.Admit(ctx, req); !errors.Is(err, projectroot.ErrInvalidRootSet) {
			t.Fatalf("Admit(review of replaced folder) = %v", err)
		}
	})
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
				LastResultID: "result-1",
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
		prep, ok, err := f.records.LatestPreparation(ctx, f.actor, f.workerID)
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
				Generation: prep.BindingGeneration,
				LaneLanded: true,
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
				LastResultID: "result-1",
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

func TestBaseStatesCarriedThroughSecondWriteRoundSameAndOtherFolder(t *testing.T) {
	ctx := t.Context()
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootsA := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirA, IsPrimary: true}}
	rootsB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: dirB, IsPrimary: true}}
	rootsAJSON, err := json.Marshal([]api.WorkerJobRoot{{ID: "r1", Label: "repo", Path: dirA, IsPrimary: true}})
	testutil.FailErr(t, "marshal rootsA", err)

	cases := []struct {
		name           string
		baseMerge      string
		baseCheckpoint string
		baseResultJSON string
		baseDisp       string
		wantOtherErr   bool
		wantErrReason  bool
		thenSettle     string
	}{
		{name: "unchanged", baseMerge: "aborted", baseResultJSON: `{"status":"complete"}`, wantOtherErr: false},
		{name: "open", baseMerge: "pending", baseCheckpoint: "cp-base", wantOtherErr: true, thenSettle: workerrecords.ChangeLanded},
		{name: "shelved", baseMerge: "pending", baseCheckpoint: "cp-base", baseDisp: workerrecords.ChangeShelved, wantOtherErr: true, thenSettle: workerrecords.ChangeRejected},
		{name: "landed", baseMerge: "merged", baseCheckpoint: "cp-base", baseDisp: workerrecords.ChangeLanded, wantOtherErr: false},
		{name: "rejected", baseMerge: "rejected", baseCheckpoint: "cp-base", baseDisp: workerrecords.ChangeRejected, wantOtherErr: false},
		{name: "unknown", baseMerge: "pending", baseCheckpoint: "", wantOtherErr: true, wantErrReason: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
			records := workerrecords.New(sqlDB)
			actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
			ws := &fakeWorkspaces{base: t.TempDir()}
			svc := workerlane.New(ws, records)

			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, scope_json, merge_status, result_json, workspace_roots_json, prompt, brief, created_at)
				VALUES ('job-p', ?, 'coord', 'implementer', 'running', '{"mode":"write"}', ?, ?, ?, 'p', 'b', '2026-01-01T00:00:00Z')`,
				testdbseed.DefaultProjectID, tc.baseMerge, tc.baseResultJSON, string(rootsAJSON))
			testutil.FailErr(t, "seed parent job", err)
			wP, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "wp"}, workerrecords.WorkerSpec{Name: "parent", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
			testutil.FailErr(t, "create parent", err)
			_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "rp"}, wP.WorkerID, workerrecords.RoundSpec{JobID: "job-p", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit parent", err)
			_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = 'job-p'`)
			testutil.FailErr(t, "complete parent job", err)
			_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-p', 'job-p', 'complete', '2026-01-01T00:01:00Z')`)
			testutil.FailErr(t, "insert res-p", err)
			if tc.baseCheckpoint == "" {
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = NULL, legacy_folder_holders = 1 WHERE job_id = 'job-p'`)
			} else {
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = ? WHERE job_id = 'job-p'`, tc.baseCheckpoint)
			}
			testutil.FailErr(t, "settle parent", err)
			switch tc.baseDisp {
			case workerrecords.ChangeShelved:
				_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "sh-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
				testutil.FailErr(t, "shelve parent", err)
			case workerrecords.ChangeLanded:
				_, err = sqlDB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('lc-p', 'job-p', ?, '2026-01-01T00:02:00Z')`, dirA)
				testutil.FailErr(t, "insert landed_changes", err)
				_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "land-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "lc-p"})
				testutil.FailErr(t, "land parent", err)
			case workerrecords.ChangeRejected:
				_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeRejected})
				testutil.FailErr(t, "reject parent", err)
			}

			// Child already has a lane prepared in folder A (e.g. round 1 ran without changes).
			wC, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "wc"}, workerrecords.WorkerSpec{Name: "child", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: "res-p"})
			testutil.FailErr(t, "create child", err)
			laneRoot := t.TempDir()
			testbaseline.RecordBranch(t, "r1", dirA, laneRoot)
			_, err = records.RecordPreparation(ctx, actor, workerrecords.Op{ID: "prep-1"}, wC.WorkerID, workerrecords.Preparation{
				BaseResultID: "res-p", PreparationRef: laneRoot, BindingGeneration: 1,
			})
			testutil.FailErr(t, "record child lane A", err)

			// Same folder A: always goes for every base state including unknown.
			if err := svc.CheckNextRoundWorkspace(ctx, fakeState{}, nil, fakeCheckpoints{}, actor, wC.WorkerID, rootsA); err != nil {
				t.Fatalf("CheckNextRoundWorkspace(%s, same folder A) = %v, want nil", tc.name, err)
			}

			// Different folder B:
			err = svc.CheckNextRoundWorkspace(ctx, fakeState{}, nil, fakeCheckpoints{}, actor, wC.WorkerID, rootsB)
			if tc.wantOtherErr {
				var mismatch *workerlane.WorkspaceMismatchError
				if !errors.As(err, &mismatch) {
					t.Fatalf("CheckNextRoundWorkspace(%s, folder B) = %v, want WorkspaceMismatchError", tc.name, err)
				}
				if tc.wantErrReason && mismatch.Err == nil {
					t.Fatalf("CheckNextRoundWorkspace(%s, folder B) mismatch.Err = nil, want unknown reason", tc.name)
				}
				if tc.thenSettle != "" {
					switch tc.thenSettle {
					case workerrecords.ChangeLanded:
						_, err = sqlDB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('lc-p2', 'job-p', ?, '2026-01-01T00:03:00Z')`, dirA)
						testutil.FailErr(t, "insert landed_changes", err)
						_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "settle-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "lc-p2"})
					case workerrecords.ChangeRejected:
						_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "settle-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeRejected})
					}
					testutil.FailErr(t, "settle parent", err)
					if err := svc.CheckNextRoundWorkspace(ctx, fakeState{}, nil, fakeCheckpoints{}, actor, wC.WorkerID, rootsB); err != nil {
						t.Fatalf("CheckNextRoundWorkspace(%s after %s, folder B) = %v, want nil", tc.name, tc.thenSettle, err)
					}
				}
			} else if err != nil {
				t.Fatalf("CheckNextRoundWorkspace(%s, folder B) = %v, want nil", tc.name, err)
			}
		})
	}
}

// A round recorded without its folders ran in the lane it was given, not in
// one that a later round of its worker got for another folder.
func TestAnOlderRoundIsJudgedByItsOwnLane(t *testing.T) {
	f := newRoundFixture(t)
	first, _, err := f.records.LatestPreparation(t.Context(), f.actor, f.workerID)
	testutil.FailErr(t, "read lane", err)
	folderA := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: t.TempDir(), IsPrimary: true}}
	folderB := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: t.TempDir(), IsPrimary: true}}
	testbaseline.RecordBranch(t, "r1", folderA[0].Path, first.PreparationRef)

	f.round(t, "job-2", "", "")
	second := t.TempDir()
	testbaseline.RecordBranch(t, "r1", folderB[0].Path, second)
	_, err = f.records.RecordPreparation(t.Context(), f.actor, workerrecords.Op{ID: "lane-2"}, f.workerID, workerrecords.Preparation{PreparationRef: second, BindingGeneration: first.BindingGeneration + 1})
	testutil.FailErr(t, "record the second lane", err)

	testutil.FailErr(t, "first round in its folder", f.lanes.CheckResultWorkspace(t.Context(), "job-1", "result-1", folderA))
	testutil.FailErr(t, "second round in its folder", f.lanes.CheckResultWorkspace(t.Context(), "job-2", "", folderB))
	withAnother := append(slices.Clone(folderA), projectroot.RootRef{ID: "r2", Label: "docs", Path: t.TempDir()})
	testutil.FailErr(t, "first round beside a folder attached since", f.lanes.CheckResultWorkspace(t.Context(), "job-1", "result-1", withAnother))
	if err := f.lanes.CheckResultWorkspace(t.Context(), "job-1", "result-1", folderB); !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
		t.Fatalf("the first round in the second's folder = %v, want a mismatch", err)
	}
	build := workerlane.Request{Actor: f.actor, WorkerID: f.workerID, ActiveRootID: "r1", Facts: workerlane.Facts{Write: true, BuildFrom: "cp-job-1", Generation: first.BindingGeneration + 1}}
	build.Op, build.Roots = workerrecords.Op{ID: "build-elsewhere"}, folderB
	if _, err := f.lanes.Admit(t.Context(), build); !errors.Is(err, workerlane.ErrWorkspaceMismatch) {
		t.Fatalf("a lane on the first round in the second's folder = %v, want a mismatch", err)
	}
	build.Op, build.Roots = workerrecords.Op{ID: "build-beside"}, withAnother
	_, err = f.lanes.Admit(t.Context(), build)
	testutil.FailErr(t, "a lane on the first round beside a folder attached since", err)
	source, _, err := workerrecords.JobsOf(f.records).CheckpointFolderSource(t.Context(), "cp-job-1")
	testutil.FailErr(t, "read the checkpoint's folders", err)
	if source.PreparationRef != first.PreparationRef {
		t.Fatalf("checkpoint's lane = %q, want %q", source.PreparationRef, first.PreparationRef)
	}
}
