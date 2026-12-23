package workertopology_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

func newStorageTopologyFixture(t *testing.T, name, sessionID, wfRunID string) (*db.Store, *workerrecords.Store, *worker.SQLQueue, *worker.TaskReads, *interceptQueue, *workertopology.Runtime) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, name+".db")
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	if wfRunID != "" {
		insertWorkflowRun(t, sqlDB, wfRunID, sessionID)
	}
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	sqlQueue, tasks := services.Queue, services.Tasks
	sqlQueue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	iq := &interceptQueue{WorkerQueue: sqlQueue}
	rt := workertopology.New(records, iq, tasks)
	allowTopologyGate(rt)
	return sqlDB, records, sqlQueue, tasks, iq, rt
}

// settleJobAsStoredNeedsDecision drives a dispatched job through SQLQueue to a
// settled complete row carrying a needs_decision result payload, matching the
// stored shape projectWorkerUnit maps to LegStatusRunning.
func settleJobAsStoredNeedsDecision(t *testing.T, ctx context.Context, sqlDB *db.Store, sqlQueue *worker.SQLQueue, jobID string) {
	t.Helper()
	claimed, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("ClaimNext = %+v, want job %s", claimed, jobID)
	}
	won, err := sqlQueue.Complete(ctx, claimed, api.WorkerResult{
		Status:  "complete",
		Summary: "placeholder",
	})
	testutil.FailErr(t, "Complete", err)
	if !won {
		t.Fatalf("Complete lost claim for job %s", jobID)
	}
	_, err = sqlDB.ExecContext(ctx,
		`UPDATE worker_jobs SET result_json = ? WHERE id = ?`,
		`{"status":"needs_decision","summary":"awaiting coordinator decision"}`,
		jobID,
	)
	testutil.FailErr(t, "store needs_decision result_json", err)
}

func TestRuntimeAbortOnlyNeedsDecisionUnitsClosesWorkersAndConverges(t *testing.T) {
	const sessionID = "coord-needs-decision-only"
	const wfRunID = "wf-needs-decision-only"
	sqlDB, records, sqlQueue, tasks, iq, rt := newStorageTopologyFixture(t, "needs-decision-only", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{ID: "u-nd-0", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Probe 0", Phase: "triage"},
		{ID: "u-nd-1", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Probe 1", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	for _, u := range units {
		dispatched, dErr := rt.DispatchUnit(ctx, batch.ID, u.ID)
		testutil.FailErr(t, "DispatchUnit", dErr)
		settleJobAsStoredNeedsDecision(t, ctx, sqlDB, sqlQueue, dispatched.JobID)
	}

	preBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch before abort", err)
	if preBatch.Status != orchestration.TopologyBatchActive {
		t.Fatalf("pre-abort batch status = %q, want active", preBatch.Status)
	}

	// Fail the first AbortBatch attempt after abort intent is recorded, then
	// retry to verify convergence to a single terminal TopologyBatchAborted.
	transientErr := errors.New("transient cancel probe failure")
	var attempts atomic.Int32
	iq.mu.Lock()
	iq.onBeforeCancel = func(_ context.Context, _ string) error {
		if attempts.Add(1) == 1 {
			return transientErr
		}
		return nil
	}
	iq.mu.Unlock()

	if aErr := rt.AbortBatch(ctx, batch.ID, "human_abort"); !errors.Is(aErr, transientErr) {
		t.Fatalf("first AbortBatch err = %v, want %v", aErr, transientErr)
	}
	// Abort intent is recorded before cancellations, so DispatchUnit cannot admit
	// new work while abort is incomplete.
	if _, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID); dErr == nil || errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit between failed abort and retry = %v, want abort-incomplete error", dErr)
	}

	// Retry AbortBatch: must close both needs_decision workers and publish Aborted.
	testutil.FailErr(t, "retry AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))

	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch after abort", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
		t.Fatalf("batch = (%q, %q), want (aborted, human_abort)", gotBatch.Status, gotBatch.Reason)
	}

	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	gotUnits, err := rt.ListUnits(ctx, batch.ID)
	testutil.FailErr(t, "ListUnits after abort", err)
	for _, u := range gotUnits {
		if u.Status != api.LegStatusCanceled {
			t.Fatalf("unit %s status = %q, want canceled", u.WorkID, u.Status)
		}
		w, wErr := records.Worker(ctx, actor, u.WorkerID)
		testutil.FailErr(t, "Worker "+u.WorkID, wErr)
		if w.ClosedAt == "" || w.ClosedReason != "human_abort" {
			t.Fatalf("worker %s closed = (%q, %q), want non-empty human_abort", u.WorkID, w.ClosedAt, w.ClosedReason)
		}
	}

	// Later DispatchUnit returns ErrTopologyBatchAborted (not abort incomplete).
	if _, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID); !errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit after confirmed abort = %v, want ErrTopologyBatchAborted", dErr)
	}

	// Idempotent retry preserves the same terminal aborted outcome.
	testutil.FailErr(t, "idempotent AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))

	// Cold reload from SQLite storage sees both closed needs_decision units as canceled.
	cold := workertopology.New(records, sqlQueue, tasks)
	allowTopologyGate(cold)
	reloadedID, ok, err := cold.BatchByWorkflowRun(ctx, wfRunID)
	testutil.FailErr(t, "cold BatchByWorkflowRun", err)
	if !ok {
		t.Fatal("cold BatchByWorkflowRun returned ok=false")
	}
	reloadedUnits, err := cold.ListUnits(ctx, reloadedID)
	testutil.FailErr(t, "cold ListUnits", err)
	for _, u := range reloadedUnits {
		if u.Status != api.LegStatusCanceled {
			t.Fatalf("reloaded unit %s status = %q, want canceled", u.WorkID, u.Status)
		}
	}
}

func TestRuntimeAbortMixedCompletedAndNeedsDecisionUnits(t *testing.T) {
	const sessionID = "coord-mixed-needs-decision"
	const wfRunID = "wf-mixed-needs-decision"
	sqlDB, records, sqlQueue, tasks, _, rt := newStorageTopologyFixture(t, "mixed-needs-decision", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Completed probe", Phase: "triage"},
		{ID: "u-nd", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Needs decision probe", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable leg",
	})
	testutil.FailErr(t, "DispatchAndSettle probe-0", err)
	if settled.Status != api.LegStatusComplete {
		t.Fatalf("probe-0 status = %q, want complete", settled.Status)
	}

	dispatched, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "DispatchUnit probe-1", err)
	settleJobAsStoredNeedsDecision(t, ctx, sqlDB, sqlQueue, dispatched.JobID)

	testutil.FailErr(t, "AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))

	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
		t.Fatalf("batch = (%q, %q), want (aborted, human_abort)", gotBatch.Status, gotBatch.Reason)
	}

	gotDone, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "GetUnit probe-0", err)
	if gotDone.Status != api.LegStatusComplete || gotDone.Summary != "usable leg" {
		t.Fatalf("probe-0 = (%q, %q), want (complete, usable leg)", gotDone.Status, gotDone.Summary)
	}

	gotND, err := rt.GetUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "GetUnit probe-1", err)
	if gotND.Status != api.LegStatusCanceled {
		t.Fatalf("probe-1 status = %q, want canceled", gotND.Status)
	}

	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	w, err := records.Worker(ctx, actor, units[1].WorkerID)
	testutil.FailErr(t, "Worker probe-1", err)
	if w.ClosedAt == "" || w.ClosedReason != "human_abort" {
		t.Fatalf("probe-1 worker closed = (%q, %q), want non-empty human_abort", w.ClosedAt, w.ClosedReason)
	}
}

func TestRuntimeGetBatchPromotesAbortedAfterPartialAbortFailure(t *testing.T) {
	const sessionID = "coord-partial-abort-getbatch"
	const wfRunID = "wf-partial-abort-getbatch"
	_, _, sqlQueue, tasks, iq, rt := newStorageTopologyFixture(t, "partial-abort-getbatch", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Done", Phase: "triage"},
		{ID: "u-cancel", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Cancel", Phase: "triage"},
		{ID: "u-late", WorkID: "probe-2", AgentType: "path-explorer", Prompt: "Late", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	_, err = workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable leg",
	})
	testutil.FailErr(t, "DispatchAndSettle probe-0", err)

	u1, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "DispatchUnit probe-1", err)
	u2, err := rt.DispatchUnit(ctx, batch.ID, units[2].ID)
	testutil.FailErr(t, "DispatchUnit probe-2", err)

	// Fail AbortBatch on probe-2 after probe-1's cancel already won.
	failSecond := errors.New("storage busy on second cancel")
	iq.mu.Lock()
	iq.onBeforeCancel = func(_ context.Context, jobID string) error {
		if jobID == u2.JobID {
			return failSecond
		}
		return nil
	}
	iq.mu.Unlock()

	if aErr := rt.AbortBatch(ctx, batch.ID, "human_abort"); !errors.Is(aErr, failSecond) {
		t.Fatalf("first AbortBatch err = %v, want %v", aErr, failSecond)
	}
	if task, ok := tasks.Get(u1.JobID); !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("probe-1 job = (%v, %+v), want canceled", ok, task)
	}

	// Before AbortBatch is retried, probe-2 finishes on its own.
	claimed, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext probe-2", err)
	if claimed == nil || claimed.ID != u2.JobID {
		t.Fatalf("ClaimNext = %+v, want %s", claimed, u2.JobID)
	}
	won, err := sqlQueue.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "late finish"})
	testutil.FailErr(t, "Complete probe-2", err)
	if !won {
		t.Fatal("probe-2 Complete lost claim")
	}

	// GetBatch must promote to TopologyBatchAborted because abort already won probe-1.
	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
		t.Fatalf("GetBatch = (%q, %q), want (aborted, human_abort)", gotBatch.Status, gotBatch.Reason)
	}

	// Retrying AbortBatch converges cleanly to the same terminal aborted outcome.
	iq.mu.Lock()
	iq.onBeforeCancel = nil
	iq.mu.Unlock()
	testutil.FailErr(t, "retry AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
}
