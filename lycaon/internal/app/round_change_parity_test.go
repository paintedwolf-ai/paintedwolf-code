package app

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestRoundChangeParityAcrossAllReaders verifies that Snapshot.RoundChange (Read and ReadBounded),
// workerroster EarlierUnresolvedCount, workerroster ResultFacts/ResultNotice, and coordinationrecords
// WorkerRounds distinguish a pending decision from recorded evidence of changes.
func TestRoundChangeParityAcrossAllReaders(t *testing.T) {
	cases := []struct {
		name              string
		checkpoint        string
		changeState       string
		writeScope        bool
		mergeStatus       api.WorkerMergeStatus
		wantChange        workerstate.ResultChange
		wantNoticeDisp    string
		wantChangedRow    int64
		wantUnresolvedCnt int
	}{
		{
			name: "checkpoint_open", checkpoint: "cp-1", writeScope: true, mergeStatus: api.WorkerMergeStatusPending,
			wantChange: workerstate.ResultChangeOpen, wantNoticeDisp: "pending", wantChangedRow: 1, wantUnresolvedCnt: 1,
		},
		{
			name: "no_checkpoint_pending_write", writeScope: true, mergeStatus: api.WorkerMergeStatusPending,
			wantChange: workerstate.ResultChangeOpen, wantNoticeDisp: "pending", wantChangedRow: 0, wantUnresolvedCnt: 1,
		},
		{
			name: "no_checkpoint_applying_write", writeScope: true, mergeStatus: api.WorkerMergeStatusApplying,
			wantChange: workerstate.ResultChangeOpen, wantNoticeDisp: "pending", wantChangedRow: 0, wantUnresolvedCnt: 1,
		},
		{
			name: "checkpoint_merged_job", checkpoint: "cp-1", writeScope: true, mergeStatus: api.WorkerMergeStatusMerged,
			wantChange: workerstate.ResultChangeLanded, wantNoticeDisp: "landed", wantChangedRow: 1, wantUnresolvedCnt: 0,
		},
		{
			name: "checkpoint_rejected_job", checkpoint: "cp-1", writeScope: true, mergeStatus: api.WorkerMergeStatusRejected,
			wantChange: workerstate.ResultChangeRejected, wantNoticeDisp: "rejected", wantChangedRow: 1, wantUnresolvedCnt: 0,
		},
		{
			name: "checkpoint_shelved", checkpoint: "cp-1", changeState: workerrecords.ChangeShelved, writeScope: true, mergeStatus: api.WorkerMergeStatusPending,
			wantChange: workerstate.ResultChangeShelved, wantNoticeDisp: "shelved", wantChangedRow: 1, wantUnresolvedCnt: 1,
		},
		{
			name: "no_checkpoint_aborted", writeScope: true, mergeStatus: api.WorkerMergeStatusAborted,
			wantChange: workerstate.ResultChangeNone, wantNoticeDisp: "none", wantChangedRow: 0, wantUnresolvedCnt: 0,
		},
		{
			name: "read_only_pending", writeScope: false, mergeStatus: api.WorkerMergeStatusPending,
			wantChange: workerstate.ResultChangeNone, wantNoticeDisp: "none", wantChangedRow: 0, wantUnresolvedCnt: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sqlDB := testdbfixture.Open(t, "round-change-parity.db")
			testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
			testdbseed.InsertChildSession(t, sqlDB, "sess-child", "sess-coord")

			records := workerrecords.New(sqlDB)
			coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
			created, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
				Name: "builder", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child",
			})
			testutil.FailErr(t, "CreateWorker", err)

			services := worker.NewSQLServices(sqlDB, 2)
			queue := services.Queue
			mode := api.TaskScopeModeRead
			if tc.writeScope {
				mode = api.TaskScopeModeWrite
			}
			_, err = queue.Enqueue(ctx, api.WorkerTask{
				ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "sess-coord", ChildSessionID: "sess-child",
				WorkspacePath: "/tmp/proj", AgentType: "implementer", Prompt: "work", Brief: "work",
				Scope: &api.TaskScope{Mode: mode}, ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "Enqueue job-1", err)
			_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-1"}, created.WorkerID, workerrecords.RoundSpec{
				JobID: "job-1", ExecutionTarget: "local", Instruction: "do work",
			})
			testutil.FailErr(t, "AdmitRound job-1", err)
			_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = ? WHERE id = 'job-1'`, string(tc.mergeStatus))
			testutil.FailErr(t, "set job-1 state", err)
			_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('res-1', 'job-1', 'complete', '{"status":"complete","summary":"done"}', ?)`, recordsSeedTime)
			testutil.FailErr(t, "insert res-1", err)
			_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = 'job-1'`, recordsSeedTime, tc.checkpoint)
			testutil.FailErr(t, "settle job-1", err)
			if tc.changeState != "" {
				_, err = records.SetChange(ctx, coord, workerrecords.Op{ID: "disp-1"}, "res-1", workerrecords.Change{State: tc.changeState, ShelveReason: "paused"})
				testutil.FailErr(t, "SetChange res-1", err)
			}

			// Start an unsettled round 2 so round 1 is an "earlier" settled round for EarlierUnresolvedCount.
			_, err = queue.Enqueue(ctx, api.WorkerTask{
				ID: "job-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "sess-coord", ChildSessionID: "sess-child",
				WorkspacePath: "/tmp/proj", AgentType: "implementer", Prompt: "next", Brief: "next",
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "Enqueue job-2", err)
			_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-2"}, created.WorkerID, workerrecords.RoundSpec{
				JobID: "job-2", ExecutionTarget: "local", Instruction: "next work",
			})
			testutil.FailErr(t, "AdmitRound job-2", err)

			// 1. workerops.Reader.Read and ReadBounded must agree on Snapshot.RoundChange.
			reader := workerops.NewReader(records, services.Tasks, nil, nil, nil)
			w, err := records.Worker(ctx, coord, created.WorkerID)
			testutil.FailErr(t, "Worker", err)
			fullSnap, err := reader.Read(ctx, coord, w)
			testutil.FailErr(t, "Read", err)
			boundedSnap, err := reader.ReadBounded(ctx, coord, w, 10)
			testutil.FailErr(t, "ReadBounded", err)
			if got := fullSnap.RoundChange(fullSnap.Rounds[0]); got != tc.wantChange {
				t.Fatalf("Read Snapshot.RoundChange = %q, want %q", got, tc.wantChange)
			}
			if got := boundedSnap.RoundChange(boundedSnap.Rounds[0]); got != tc.wantChange {
				t.Fatalf("ReadBounded Snapshot.RoundChange = %q, want %q", got, tc.wantChange)
			}

			// 2 & 3. workerroster Build (EarlierUnresolvedCount), ResultFacts, and ResultNotice.
			rosterSrc := workerroster.Source{Reader: reader, Shown: workerroster.NewShownQuestions()}
			roster, err := rosterSrc.Build(ctx, "sess-coord")
			testutil.FailErr(t, "roster Build", err)
			if len(roster.Rows) != 1 || roster.Rows[0].EarlierUnresolvedCount != tc.wantUnresolvedCnt {
				t.Fatalf("EarlierUnresolvedCount = %+v, want %d", roster.Rows, tc.wantUnresolvedCnt)
			}
			disp, _, ok, err := rosterSrc.ResultFacts(ctx, "job-1")
			testutil.FailErr(t, "ResultFacts", err)
			if !ok || disp != tc.wantNoticeDisp {
				t.Fatalf("ResultFacts = (%q, %v), want (%q, true)", disp, ok, tc.wantNoticeDisp)
			}
			notice, _, err := rosterSrc.ResultNotice(ctx, "job-1")
			testutil.FailErr(t, "ResultNotice", err)
			if notice == nil || notice.Disposition != tc.wantNoticeDisp {
				t.Fatalf("ResultNotice = %+v, want disposition %q", notice, tc.wantNoticeDisp)
			}

			// 4. coordinationrecords WorkerRounds.Changed.
			workerSrc := appWorkerRosterSource{
				projectID:   testdbseed.DefaultProjectID,
				rootSession: "sess-coord",
				tasks:       services.Tasks,
				records:     records,
			}
			readers := &recordrelations.Readers{}
			coordinationrecords.Bind(readers, coordinationrecords.Deps{
				RootSessionID: "sess-coord",
				Workers:       workerSrc,
			})
			rows, _, err := readers.WorkerRounds(ctx, recordrelations.Request{Equal: map[string]any{"worker_id": created.WorkerID}})
			testutil.FailErr(t, "coordinationrecords WorkerRounds", err)
			foundR1 := false
			for _, row := range rows {
				if row.Round != nil && *row.Round == 1 {
					foundR1 = true
					if row.Changed == nil || *row.Changed != tc.wantChangedRow {
						t.Fatalf("coordinationrecords WorkerRounds.Changed = %v, want %d", row.Changed, tc.wantChangedRow)
					}
				}
			}
			if !foundR1 {
				t.Fatal("coordinationrecords WorkerRounds missing round 1")
			}
		})
	}
}

func TestRoundChangeReadersPropagateDamagedJobErrors(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "round-change-damaged.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "sess-child", "sess-coord")

	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	created, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
		Name: "builder", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child",
	})
	testutil.FailErr(t, "CreateWorker", err)
	services := worker.NewSQLServices(sqlDB, 2)
	queue := services.Queue
	_, err = queue.Enqueue(ctx, api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "sess-coord", ChildSessionID: "sess-child",
		WorkspacePath: "/tmp/proj", AgentType: "implementer", Prompt: "work", Brief: "work",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "Enqueue", err)
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local", Instruction: "do work",
	})
	testutil.FailErr(t, "AdmitRound", err)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('res-1', 'job-1', 'complete', '{"status":"complete","summary":"done"}', ?)`, recordsSeedTime)
	testutil.FailErr(t, "insert res-1", err)
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = 'cp-1' WHERE job_id = 'job-1'`, recordsSeedTime)
	testutil.FailErr(t, "settle job-1", err)
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'unheard-of' WHERE id = 'job-1'`)
	testutil.FailErr(t, "damage job-1", err)

	reader := workerops.NewReader(records, services.Tasks, nil, nil, nil)
	w, err := records.Worker(ctx, coord, created.WorkerID)
	testutil.FailErr(t, "Worker", err)
	snap, err := reader.ReadBounded(ctx, coord, w, 10)
	testutil.FailErr(t, "read the worker of a damaged job", err)
	if snap.View.State != api.WorkerStateRecovering || snap.View.Reason != workerstate.ReasonResultUnread {
		t.Fatalf("worker of a damaged job = %+v", snap.View)
	}
	rosterSrc := workerroster.Source{Reader: reader, Shown: workerroster.NewShownQuestions()}
	if _, _, _, err := rosterSrc.ResultFacts(ctx, "job-1"); err == nil {
		t.Fatal("ResultFacts succeeded on damaged job")
	}
	if _, _, err := rosterSrc.ResultNotice(ctx, "job-1"); err == nil {
		t.Fatal("ResultNotice succeeded on damaged job")
	}
	workerSrc := appWorkerRosterSource{
		projectID:   testdbseed.DefaultProjectID,
		rootSession: "sess-coord",
		tasks:       services.Tasks,
		records:     records,
	}
	rounds, _, err := workerSrc.WorkerRounds(ctx, created.WorkerID)
	testutil.FailErr(t, "read sealed history independently of live merge status", err)
	if len(rounds) != 1 || rounds[0].Changed() == nil || !*rounds[0].Changed() {
		t.Fatalf("stored evidence lost after merge status damage: %+v", rounds)
	}
}
