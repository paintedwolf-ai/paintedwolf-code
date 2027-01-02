package workertopology_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

type allowWorkflow struct{}

func (allowWorkflow) AssertRunnable(context.Context, string) error            { return nil }
func (allowWorkflow) AssertWorkerTask(context.Context, *api.WorkerTask) error { return nil }

func insertWorkflowRun(t *testing.T, sqlDB *db.Store, runID, sessionID string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO workflow_runs (
			id, project_id, session_id, workflow_id, workflow_version, status, current_phase,
			revision, created_at, updated_at
		) VALUES (?, ?, ?, 'bugbash', '1.0.0', 'running', 'triage', 1, ?, ?)`,
		runID, testdbseed.DefaultProjectID, sessionID, now, now)
	testutil.FailErr(t, "insert workflow_run "+runID, err)
}

func TestRuntimeBatchDispatchAndReload(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "topology.db")
	const sessionID = "coord-topo"
	const runID = "wf-run-1"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	queue, tasks := services.Queue, services.Tasks
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	rt := workertopology.New(records, queue, tasks)
	rt.Coordination = admissiontest.Allow()
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: runID,
		Pattern:       orchestration.TopologyPipeline,
	}, []orchestration.TopologyUnit{
		{ID: "u-read", WorkID: "stage-scan", AgentType: "path-explorer", Prompt: "Scan paths", Phase: "triage"},
		{ID: "u-write", ParentID: "u-read", WorkID: "stage-fix", AgentType: "implementer", Prompt: "Fix bug", Phase: "triage"},
		{ID: "u-idle", WorkID: "stage-verify", AgentType: "code-reviewer", Prompt: "Review fix", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)
	if len(units) != 3 || units[1].ParentID != units[0].ID {
		t.Fatalf("created units = %+v", units)
	}

	gotBySession, ok, err := rt.BatchBySession(ctx, sessionID)
	testutil.FailErr(t, "BatchBySession", err)
	if !ok || gotBySession != batch.ID {
		t.Fatalf("BatchBySession = (%q, %v), want (%q, true)", gotBySession, ok, batch.ID)
	}

	updated := units[0]
	updated.Prompt = "Scan paths thoroughly"
	testutil.FailErr(t, "UpdateUnit", rt.UpdateUnit(ctx, "change", batch.ID, updated))
	statusOnly := updated
	statusOnly.Prompt = ""
	testutil.FailErr(t, "status update", rt.UpdateUnit(ctx, "change", batch.ID, statusOnly))

	settledRead, err := workertopologytest.DispatchAndSettle(ctx, rt, queue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:           "complete",
		Summary:          "Scanned target tree.",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
	})
	testutil.FailErr(t, "DispatchAndSettle complete", err)
	readJob, found, err := tasks.ReadTask(ctx, settledRead.JobID)
	if err != nil || !found || readJob.Prompt != updated.Prompt {
		t.Fatalf("status update changed worker instructions: %+v, %v", readJob, err)
	}
	if settledRead.Status != api.LegStatusComplete || settledRead.Summary != "Scanned target tree." {
		t.Fatalf("settledRead = %+v", settledRead)
	}

	rt.Coordination.Allows = func(_ context.Context, session, _ string, worker bool) (bool, bool) {
		return !worker, session == sessionID
	}
	replayed, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "replay read after a profile change", err)
	if replayed.Status != api.LegStatusComplete || replayed.JobID != settledRead.JobID {
		t.Fatalf("replay changed completed work: %+v", replayed)
	}
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	rejection := toolrejection.AsToolReject(err)
	if rejection == nil || rejection.Code != policycode.CoordinationRecordsProfileRequired || rejection.Data["agent_type"] != "implementer" {
		t.Fatalf("dispatch with coordination withdrawn: %v", err)
	}
	rt.Coordination = admissiontest.Allow()
	dispatchedWrite, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "DispatchUnit", err)
	if dispatchedWrite.Status != api.LegStatusDispatched || dispatchedWrite.JobID == "" {
		t.Fatalf("dispatchedWrite = %+v", dispatchedWrite)
	}

	statuses, err := rt.WorkflowWorkStatuses(ctx, runID)
	testutil.FailErr(t, "WorkflowWorkStatuses", err)
	if statuses["stage-scan"] != api.LegStatusComplete || statuses["stage-fix"] != api.LegStatusDispatched || statuses["stage-verify"] != api.LegStatusPending {
		t.Fatalf("WorkflowWorkStatuses = %+v", statuses)
	}

	cold := workertopology.New(records, queue, tasks)

	cold.Coordination = admissiontest.Allow()
	reloadedID, ok, err := cold.BatchByWorkflowRun(ctx, runID)
	testutil.FailErr(t, "cold BatchByWorkflowRun", err)
	if !ok || reloadedID == "" {
		t.Fatalf("cold BatchByWorkflowRun = (%q, %v)", reloadedID, ok)
	}
	reloadedBatch, err := cold.GetBatch(ctx, reloadedID)
	testutil.FailErr(t, "cold GetBatch", err)
	if reloadedBatch.Status != orchestration.TopologyBatchActive {
		t.Fatalf("cold batch status = %q, want active", reloadedBatch.Status)
	}
}

func TestRuntimeDispatchAndSettleFailedStage(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "topology-fail.db")
	const sessionID = "coord-topo-fail"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 4)
	queue, tasks := services.Queue, services.Tasks
	rt := workertopology.New(records, queue, tasks)
	rt.Coordination = admissiontest.Allow()
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: sessionID,
		ProjectID: testdbseed.DefaultProjectID,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "stage-1", AgentType: "path-explorer", Prompt: "Probe"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	failedUnit, err := workertopologytest.DispatchAndSettle(ctx, rt, queue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "failed",
		Summary: "Probe failed",
	})
	testutil.FailErr(t, "DispatchAndSettle failed", err)
	if failedUnit.Status != api.LegStatusFailed {
		t.Fatalf("failedUnit = %+v", failedUnit)
	}
	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch failed", err)
	if gotBatch.Status != orchestration.TopologyBatchFailed {
		t.Fatalf("batch status = %q, want failed", gotBatch.Status)
	}
}

type unreadableJobs struct {
	worker.WorkerTasks
	err  error
	gone bool
}

func (j *unreadableJobs) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if j.err != nil || j.gone {
		return nil, false, j.err
	}
	return j.WorkerTasks.ReadTask(ctx, jobID)
}

// A failed job leaves a settled round that does not say the job failed, so a
// failed read of the job must not decide the unit's status.
func TestUnitIsNotFinishedByAFailedJobRead(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "topology.db")
	const sessionID, runID = "coord-unreadable", "wf-run-unreadable"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)
	services := worker.NewSQLServices(sqlDB, 8)
	queue, jobs := services.Queue, &unreadableJobs{WorkerTasks: services.Tasks}
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	rt := workertopology.New(workerrecords.New(sqlDB), queue, jobs)
	rt.Coordination = admissiontest.Allow()
	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		WorkflowRunID: runID, Pattern: orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan", Phase: "triage"}})
	testutil.FailErr(t, "CreateBatch", err)
	unit, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "DispatchUnit", err)
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext", err)
	won, err := queue.Fail(ctx, claimed, errors.New("provider gone"))
	testutil.FailErr(t, "Fail", err)
	if !won || claimed.ID != unit.JobID {
		t.Fatalf("failed job %q, won %v, want the unit's job %q", claimed.ID, won, unit.JobID)
	}

	jobs.err = errors.New("job unreadable")
	if units, err := rt.ListUnits(ctx, batch.ID); !errors.Is(err, jobs.err) {
		t.Fatalf("units with an unreadable job = %+v, %v, want the read failure", units, err)
	}
	if statuses, err := rt.WorkflowWorkStatuses(ctx, runID); !errors.Is(err, jobs.err) {
		t.Fatalf("work statuses with an unreadable job = %v, %v, want the read failure", statuses, err)
	}
	jobs.err = nil
	got, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "GetUnit", err)
	if got.Status != api.LegStatusFailed {
		t.Fatalf("unit once its job can be read = %q, want failed", got.Status)
	}
}

func TestDamagedWorkflowUnitLeavesPeerDispatchable(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "damaged.db")
	const sessionID, runID = "coordinator", "workflow"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)
	records := workerrecords.New(sqlDB)
	svc := worker.NewSQLServices(sqlDB, 8)
	queue := svc.Queue
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	rt := workertopology.New(records, queue, svc.Tasks)
	rt.Coordination = admissiontest.Allow()
	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		WorkflowRunID: runID, Pattern: orchestration.TopologyPipeline,
	}, []orchestration.TopologyUnit{
		{ID: "read", WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths", Phase: "triage"},
		{ID: "review", WorkID: "verify", AgentType: "code-reviewer", Prompt: "Review fix", Phase: "triage"},
	})
	testutil.FailErr(t, "create workflow units", err)
	_, err = sqlDB.ExecContext(ctx, "UPDATE workers SET charter_json='[]' WHERE id=?", units[0].WorkerID)
	testutil.FailErr(t, "damage worker", err)
	rows, err := records.ByWorkflowRun(ctx, runID)
	testutil.FailErr(t, "workflow workers", err)
	if len(rows) != 2 {
		t.Fatalf("workflow workers=%d", len(rows))
	}
	for _, row := range rows {
		if (row.ID == units[0].WorkerID) != (row.Damage != nil) {
			t.Fatalf("wrong damage on %+v", row)
		}
	}
	listed, err := rt.ListUnits(ctx, batch.ID)
	testutil.FailErr(t, "list units", err)
	if len(listed) != 2 {
		t.Fatalf("workflow units=%d", len(listed))
	}
	if _, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID); !errors.Is(err, db.ErrDamaged) {
		t.Errorf("dispatch damaged unit: %v", err)
	}
	var n int
	err = sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM worker_jobs WHERE parent_session_id=?", sessionID).Scan(&n)
	testutil.FailErr(t, "count held jobs", err)
	if n != 0 {
		t.Errorf("left %d jobs", n)
	}
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "dispatch peer", err)
}
