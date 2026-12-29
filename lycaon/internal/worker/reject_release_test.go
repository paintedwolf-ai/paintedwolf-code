package worker

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRejectOverlayReleasesLaterRoundsAndAdmitsStart(t *testing.T) {
	t.Run("two_rounds_on_one_worker", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		testdbseed.InsertWorkflowRun(t, f.db, "run-coord", "coord", testdbseed.DefaultProjectID)
		progStore := progress.NewSQLStore(f.db, store.NewSQL(f.db))
		_, err := progStore.Apply(t.Context(), "coord", progress.Mutation{
			Replace: []progress.RowSpec{{Label: "Deliver"}},
		}, progress.ApplyOptions{})
		testutil.FailErr(t, "seed progress row", err)

		closure := progressclosure.New(f.records)
		closure.SetProgress(progStore)
		closure.SetNames(f.records)
		merge := &MergeService{
			Queue:     f.queue.reads,
			Branches:  f.queue.Branches,
			Store:     f.promotions,
			Sessions:  f.queue.reads,
			DataDir:   t.TempDir(),
			Accounted: closure.Release,
		}

		f.deliverWith(t, "job-1", "checkpoint-1")
		f.deliverWith(t, "job-2", "checkpoint-2")
		closure.Arm(t.Context(), "coord", "job-1")
		closure.Arm(t.Context(), "coord", "job-2")
		if got := closure.UnaccountedResults("coord"); len(got) != 2 {
			t.Fatalf("unaccounted results before reject = %+v, want 2", got)
		}

		out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject earlier round", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" {
			t.Fatalf("later rounds rejected = %v, want [job-2]", out.Later)
		}
		if got := closure.UnaccountedResults("coord"); len(got) != 0 {
			t.Fatalf("unaccounted results after reject = %+v, want empty", got)
		}
		baseline, armed := closure.Baseline("coord")
		if armed {
			t.Fatalf("closure remained armed after rejecting both rounds: %+v", baseline)
		}

		pipeline := oartest.NewCoordinatorGuardPipeline(t)
		if pipeline == nil {
			t.Fatal("stock progress guard rules failed to load")
		}
		facts := oar.NewGuardContext()
		guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "coord"}, 1, "instruct_worker", baseline, armed, facts)
		res, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
		testutil.FailErr(t, "evaluate guard after reject", err)
		if res != nil && res.Decision != nil {
			t.Fatalf("guard blocked start after rejecting both rounds: %s", res.Decision.Code)
		}
	})

	t.Run("orphaned_child_stays_latched", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		testdbseed.InsertWorkflowRun(t, f.db, "run-coord", "coord", testdbseed.DefaultProjectID)
		progStore := progress.NewSQLStore(f.db, store.NewSQL(f.db))
		_, err := progStore.Apply(t.Context(), "coord", progress.Mutation{
			Replace: []progress.RowSpec{{Label: "Deliver"}},
		}, progress.ApplyOptions{})
		testutil.FailErr(t, "seed progress row", err)

		closure := progressclosure.New(f.records)
		closure.SetProgress(progStore)
		closure.SetNames(f.records)
		merge := &MergeService{
			Queue:     f.queue.reads,
			Branches:  f.queue.Branches,
			Store:     f.promotions,
			Sessions:  f.queue.reads,
			DataDir:   t.TempDir(),
			Accounted: closure.Release,
		}

		f.deliverWith(t, "job-1", "checkpoint-1")
		f.deliverWith(t, "job-2", "checkpoint-2")

		now := timelayout.Format(time.Now().UTC())
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES ('child-stacked', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`,
			testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert stacked child session", err)
		stackedWorker, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-stacked"}, workerrecords.WorkerSpec{
			Name: "stacked", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "child-stacked",
		})
		testutil.FailErr(t, "create stacked worker", err)
		testutil.FailErr(t, "insert stacked job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-child", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-stacked",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "follow-up", Brief: "follow-up", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: "job-1"},
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-child"}, stackedWorker.WorkerID, workerrecords.RoundSpec{
			JobID: "job-child", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit stacked round", err)
		root := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "stacked.1")
		bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), "job-child", root, testbaseline.Durable(t, "root", f.db, "job-child", t.TempDir()))
		if err != nil || !bound {
			t.Fatalf("bind stacked workspace: bound=%v err=%v", bound, err)
		}
		report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'pending', result_json = ?, completed_at = ? WHERE id = 'job-child'`, string(report), now)
		testutil.FailErr(t, "complete stacked job", err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-job-child', 'job-child', 'complete', ?)`, now)
		testutil.FailErr(t, "insert stacked result", err)
		n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), CheckpointID: "checkpoint-child", JobID: "job-child",
		})
		if err != nil || n != 1 {
			t.Fatalf("settle stacked round: n=%d err=%v", n, err)
		}

		closure.Arm(t.Context(), "coord", "job-1")
		closure.Arm(t.Context(), "coord", "job-2")
		closure.Arm(t.Context(), "coord", "job-child")

		out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject with stacked child", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" || len(out.Orphaned) != 1 || out.Orphaned[0] != "job-child" {
			t.Fatalf("reject outcome = %+v, want later=[job-2] orphaned=[job-child]", out)
		}

		got := closure.UnaccountedResults("coord")
		if len(got) != 1 || got[0].Handle != "result-job-child" {
			t.Fatalf("unaccounted results after reject = %+v, want only result-job-child", got)
		}
		baseline, armed := closure.Baseline("coord")
		if !armed {
			t.Fatal("orphaned child was released despite having no durable accounting")
		}
		pipeline := oartest.NewCoordinatorGuardPipeline(t)
		if pipeline == nil {
			t.Fatal("stock progress guard rules failed to load")
		}
		facts := oar.NewGuardContext()
		guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "coord"}, 1, "instruct_worker", baseline, armed, facts)
		res, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
		testutil.FailErr(t, "evaluate guard with orphaned child", err)
		if res == nil || res.Decision == nil || res.Decision.Code != policycode.ProgressReconciliationRequired {
			t.Fatalf("guard decision with orphaned child = %+v, want %s", res, policycode.ProgressReconciliationRequired)
		}
	})
}
