package app

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerTasksSource struct {
	appWorkerRosterSource
	tasks []api.WorkerTask
}

func (s stubWorkerTasksSource) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return s.tasks, nil
}

func TestWorkerReportsReflectStoredReportEvaluatedFlagThroughSQL(t *testing.T) {
	source := stubWorkerTasksSource{
		tasks: []api.WorkerTask{
			{
				ID:     "job-failed-evaluated",
				Status: api.WorkerStatusFailed,
				Result: &api.WorkerResult{
					ReportEvaluated: true,
					CompletionReport: &api.WorkerCompletionReport{
						LegStatus: api.CompletionLegStatusBlocked,
						Brief:     "evaluated report text",
					},
				},
				Failure: &api.WorkerFailure{Code: "test_failed", Message: "unit test failed"},
			},
			{
				ID:     "job-failed-unevaluated",
				Status: api.WorkerStatusFailed,
				Result: &api.WorkerResult{
					ReportEvaluated: false,
					CompletionReport: &api.WorkerCompletionReport{
						LegStatus: api.CompletionLegStatusBlocked,
						Brief:     "host blocked report text",
					},
				},
				Failure: &api.WorkerFailure{Code: "timeout", Message: "timed out"},
			},
			{
				ID:     "job-complete-unevaluated",
				Status: api.WorkerStatusComplete,
				Result: &api.WorkerResult{
					ReportEvaluated: false,
					CompletionReport: &api.WorkerCompletionReport{
						LegStatus: api.CompletionLegStatusComplete,
						Brief:     "unreviewed worker text",
					},
				},
			},
		},
	}

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		RootSessionID: "sess-coord",
		Workers:       source,
	})
	conn := openAppRecords(t, readers, nil)

	got := queryRecords(t, conn, `SELECT task_id, report_evaluated, brief FROM worker_reports ORDER BY task_id`)
	want := []string{
		"job-complete-unevaluated|0|unreviewed worker text",
		"job-failed-evaluated|1|evaluated report text",
		"job-failed-unevaluated|0|host blocked report text",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("worker_reports = %q, want %q", got, want)
	}

	count := queryRecords(t, conn, `SELECT count(*) FROM worker_reports WHERE report_evaluated = 1`)
	if !slices.Equal(count, []string{"1"}) {
		t.Fatalf("evaluated report count = %q, want [1]", count)
	}

	rows, _, err := readers.WorkerReports(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read WorkerReports", err)
	for _, row := range rows {
		if !row.RowUntrusted {
			t.Errorf("task %s RowUntrusted = false, want true (report_evaluated=%d)", row.TaskId, row.ReportEvaluated)
		}
	}
}

func TestWorkerRoundChangedMatchesAcrossSQLAndHistoryTool(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "round-changed-parity.db")
	now := timelayout.Format(time.Now().UTC())
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('sess-child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'sess-coord', 'implementer', ?, ?, ?, 'sess-coord', NULL)`,
		testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 4)
	coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	created, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-builder"}, workerrecords.WorkerSpec{
		Name: "builder", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child",
	})
	testutil.FailErr(t, "create worker", err)

	ops := &workerops.Service{
		Reader: workerops.Reader{Records: records, Jobs: services.Tasks},
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register worker tools", worker.RegisterWorkerTools(reg, worker.WorkerToolDeps{
		Ops:   ops,
		Queue: services.Queue,
		Tasks: services.Tasks,
		Plan:  plantest.New(t, plantest.Deps(records)),
	}))

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		RootSessionID: "sess-coord",
		Workers:       appWorkerRosterSource{rootSession: "sess-coord", records: records, tasks: services.Tasks},
	})
	conn := openAppRecords(t, readers, nil)

	type historyRound struct {
		Round   int64 `json:"round"`
		Settled bool  `json:"settled"`
		Changed *bool `json:"changed"`
	}
	type historyResp struct {
		Rounds []historyRound `json:"rounds"`
	}

	assertParity := func(t *testing.T, label string, round int64, wantChanged *bool) {
		t.Helper()
		raw, err := reg.Run(t.Context(), worker.WorkerHistoryTool, map[string]any{"worker": "builder"}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-coord"},
		})
		testutil.FailErr(t, label+" worker_history", err)
		var resp historyResp
		testutil.FailErr(t, label+" decode worker_history", json.Unmarshal([]byte(raw), &resp))
		var toolRound *historyRound
		for i := range resp.Rounds {
			if resp.Rounds[i].Round == round {
				toolRound = &resp.Rounds[i]
				break
			}
		}
		if toolRound == nil {
			t.Fatalf("%s: round %d missing from worker_history: %+v", label, round, resp.Rounds)
		}

		sqlGot := queryRecords(t, conn, `SELECT round, CASE WHEN changed IS NULL THEN 'NULL' ELSE CAST(changed AS TEXT) END FROM worker_rounds WHERE round = `+
			func() string {
				if round == 1 {
					return "1"
				}
				return "2"
			}())
		wantSQL := "NULL"
		if wantChanged != nil {
			if *wantChanged {
				wantSQL = "1"
			} else {
				wantSQL = "0"
			}
		}
		wantRow := "1|" + wantSQL
		if round == 2 {
			wantRow = "2|" + wantSQL
		}
		if !slices.Equal(sqlGot, []string{wantRow}) {
			t.Fatalf("%s: worker_rounds SQL = %q, want [%q]", label, sqlGot, wantRow)
		}
		if (toolRound.Changed == nil) != (wantChanged == nil) || (wantChanged != nil && *toolRound.Changed != *wantChanged) {
			t.Fatalf("%s: worker_history changed = %v, want %v (SQL was %q)", label, toolRound.Changed, wantChanged, sqlGot)
		}
	}

	// Round 1: running -> suspended -> settled without changes.
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-1', ?, 'sess-coord', 'sess-child', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job-1", err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	assertParity(t, "running", 1, nil)

	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'held', hold_reason = 'decision' WHERE id = 'job-1'`)
	testutil.FailErr(t, "suspend job-1", err)
	assertParity(t, "suspended", 1, nil)

	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', hold_reason = '' WHERE id = 'job-1'`)
	testutil.FailErr(t, "complete job-1", err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-1', 'job-1', 'complete', ?)`, now)
	testutil.FailErr(t, "insert res-1", err)
	_, err = db.New(sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "", JobID: "job-1",
	})
	testutil.FailErr(t, "settle round 1 without changes", err)
	falseVal := false
	assertParity(t, "settled_without_changes", 1, &falseVal)

	// Round 2: settled with changes.
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-2', ?, 'sess-coord', 'sess-child', 'implementer', 'complete', 'p2', 'b2', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job-2", err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 2", err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-2', 'job-2', 'complete', ?)`, now)
	testutil.FailErr(t, "insert res-2", err)
	_, err = db.New(sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "cp-2", JobID: "job-2",
	})
	testutil.FailErr(t, "settle round 2 with changes", err)
	trueVal := true
	assertParity(t, "settled_with_changes", 2, &trueVal)
}
