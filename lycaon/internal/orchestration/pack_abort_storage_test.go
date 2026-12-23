package orchestration_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

type packInterceptQueue struct {
	worker.WorkerQueue

	mu             sync.Mutex
	onBeforeCancel func(ctx context.Context, jobID string) error
	onAfterCancel  func(ctx context.Context, jobID string)
	onAfterCancelE func(ctx context.Context, jobID string) error
}

func (q *packInterceptQueue) Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error {
	_, err := q.CancelTransition(ctx, jobID, result)
	return err
}

func (q *packInterceptQueue) CancelTransition(ctx context.Context, jobID string, result *api.WorkerResult) (bool, error) {
	q.mu.Lock()
	before := q.onBeforeCancel
	after := q.onAfterCancel
	afterErr := q.onAfterCancelE
	q.mu.Unlock()
	if before != nil {
		if err := before(ctx, jobID); err != nil {
			return false, err
		}
	}
	won, err := q.WorkerQueue.CancelTransition(ctx, jobID, result)
	if err != nil {
		return false, err
	}
	if after != nil {
		after(ctx, jobID)
	}
	if afterErr != nil {
		if lostErr := afterErr(ctx, jobID); lostErr != nil {
			return false, lostErr
		}
	}
	return won, nil
}

type packReadObserverWorkers struct {
	orchestration.TopologyWorkers

	mu              sync.Mutex
	onGetBatchEnter func(batchID string)
	dispatched      chan string
}

func (w *packReadObserverWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	unit, err := w.TopologyWorkers.DispatchUnit(ctx, batchID, unitID)
	if err == nil {
		w.dispatched <- batchID
	}
	return unit, err
}

type packOutcome struct {
	res *orchestration.RunResult
	err error
}

func (w *packReadObserverWorkers) GetBatch(ctx context.Context, batchID string) (*orchestration.TopologyBatch, error) {
	w.mu.Lock()
	hook := w.onGetBatchEnter
	w.mu.Unlock()
	if hook != nil {
		hook(batchID)
	}
	return w.TopologyWorkers.GetBatch(ctx, batchID)
}

func newStoragePackFixture(t *testing.T, name, sessionID string) (*db.Store, *worker.SQLQueue, *packInterceptQueue, *packReadObserverWorkers, *workertopology.Runtime, *orchestration.OrchestratorImpl, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, name+".db")
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	projectDir := testdbseed.OrchestrationWorkspace(t, sqlDB, sessionID)
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	sqlQueue := services.Queue
	iq := &packInterceptQueue{WorkerQueue: sqlQueue}
	rt := workertopology.New(records, iq, services.Tasks)
	rt.CoordinationGate = admissiontest.Allow()
	rt.ResolveCallerProfile = func(context.Context, string) (string, bool) { return "coordinator", true }
	obs := &packReadObserverWorkers{TopologyWorkers: rt, dispatched: make(chan string, 2)}
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: obs,
		Agents:  orchestrationtest.Registry(t),
	})
	return sqlDB, sqlQueue, iq, obs, rt, orch, projectDir
}

func storagePackSpec(count int, strategy orchestration.MergeStrategy) orchestration.TopologySpec {
	return orchestration.TopologySpec{
		Pattern:       orchestration.TopologyPack,
		Task:          "storage-backed pack abort verification",
		WorkspaceMode: orchestration.WorkspaceShared,
		Pack: &orchestration.PackSpec{
			Count:         count,
			MergeStrategy: strategy,
		},
	}
}

// awaitDispatchedPack returns once both probes are admitted, or fails with the
// run's own outcome if it ends first.
func awaitDispatchedPack(t *testing.T, rt *workertopology.Runtime, obs *packReadObserverWorkers, runDone <-chan packOutcome) (string, []orchestration.TopologyUnit) {
	t.Helper()
	var batchID string
	for range cap(obs.dispatched) {
		select {
		case batchID = <-obs.dispatched:
		case outcome := <-runDone:
			t.Fatalf("pack ended before both probes were dispatched: %+v, %v", outcome.res, outcome.err)
		}
	}
	units, err := rt.ListUnits(t.Context(), batchID)
	testutil.FailErr(t, "ListUnits", err)
	return batchID, units
}

func TestPackAbortStorageExcludesMergeWhenPackReadsMidAbort(t *testing.T) {
	ctx := t.Context()
	const sessionID = "coord-pack-mid-abort-race"
	_, sqlQueue, iq, obs, rt, orch, projectDir := newStoragePackFixture(t, "pack-mid-abort-race", sessionID)

	runDone := make(chan packOutcome, 1)
	go func() {
		res, err := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sessionID,
			Topology:  storagePackSpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		runDone <- packOutcome{res: res, err: err}
	}()

	batchID, units := awaitDispatchedPack(t, rt, obs, runDone)

	// Settle probe-0 legitimately with a usable answer; leave probe-1 open.
	claimed, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext probe-0", err)
	if claimed == nil {
		t.Fatal("ClaimNext returned nil")
	}
	won, err := sqlQueue.Complete(ctx, claimed, api.WorkerResult{
		Status:  "complete",
		Summary: "usable leg answer",
	})
	testutil.FailErr(t, "Complete probe-0", err)
	if !won {
		t.Fatal("Complete probe-0 lost claim")
	}

	var openJobID string
	for _, u := range units {
		if u.JobID != claimed.ID {
			openJobID = u.JobID
			break
		}
	}
	if openJobID == "" {
		t.Fatalf("could not identify open job among %+v", units)
	}

	// Deterministically hold AbortBatch right after CancelTransition commits
	// probe-1 = canceled in SQLite, until runPack's real settleUnits + GetBatch
	// read enters GetBatch. On the buggy pre-fix code, GetBatch computes Failed
	// immediately and runPack merges probe-0 and returns nil!
	// Signal unconditionally once installed because runPack cannot exit
	// settleUnits until CancelTransition commits probe-1 = canceled, and
	// runPack may reach GetBatch in the window between the SQLite commit and
	// onAfterCancel running.
	packEnteredGetBatch := make(chan struct{})
	var markPackRead sync.Once
	var cancelHookFired sync.Once

	obs.mu.Lock()
	obs.onGetBatchEnter = func(id string) {
		if id != batchID {
			return
		}
		markPackRead.Do(func() { close(packEnteredGetBatch) })
	}
	obs.mu.Unlock()

	iq.mu.Lock()
	iq.onAfterCancel = func(_ context.Context, jobID string) {
		if jobID != openJobID {
			return
		}
		cancelHookFired.Do(func() {
			select {
			case <-packEnteredGetBatch:
			case <-ctx.Done():
				t.Error("test ended before the pack read its batch during CancelTransition")
			}
		})
	}
	iq.mu.Unlock()

	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "Cancel pack run", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))

	outcome := <-runDone
	if outcome.res != nil {
		t.Fatalf("canceled pack run returned result %+v, want nil (must not merge completed leg after abort)", outcome.res)
	}
	var failure *orchestration.RunFailure
	if !errors.As(outcome.err, &failure) || failure.Code != orchestration.RunFailureCodeStageFailed || failure.Stage != orchestration.TopologyBindStagePack {
		t.Fatalf("pack run err = %v, want *RunFailure(stage_failed, pack)", outcome.err)
	}

	gotBatch, err := rt.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", gotBatch.Status)
	}
	status, err := orch.Status(ctx, runID)
	testutil.FailErr(t, "Status", err)
	if status.Active || status.Phase != string(orchestration.TerminationReasonHumanAbort) {
		t.Fatalf("run status = %+v, want inactive %q", status, orchestration.TerminationReasonHumanAbort)
	}
}

func TestPackAbortStorageWithMixedCompletedAndNeedsDecisionExcludesMerge(t *testing.T) {
	ctx := t.Context()
	const sessionID = "coord-pack-mixed-needs-decision"
	sqlDB, sqlQueue, _, obs, rt, orch, projectDir := newStoragePackFixture(t, "pack-mixed-needs-decision", sessionID)

	runDone := make(chan packOutcome, 1)
	go func() {
		res, err := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sessionID,
			Topology:  storagePackSpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		runDone <- packOutcome{res: res, err: err}
	}()

	batchID, _ := awaitDispatchedPack(t, rt, obs, runDone)

	// Settle first claimed job as complete ("usable leg"), second atomically as
	// stored complete+needs_decision so settleUnits never observes a transient
	// non-needs_decision complete row.
	c1, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext 1", err)
	won, err := sqlQueue.Complete(ctx, c1, api.WorkerResult{Status: "complete", Summary: "usable leg"})
	testutil.FailErr(t, "Complete 1", err)
	if !won {
		t.Fatal("Complete 1 lost claim")
	}

	c2, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext 2", err)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "BeginTx needs_decision", err)
	_, err = tx.ExecContext(ctx,
		`UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
		`{"status":"needs_decision","summary":"need coordinator choice"}`, now, c2.ID,
	)
	testutil.FailErr(t, "update worker_jobs needs_decision", err)
	_, err = tx.ExecContext(ctx,
		`UPDATE worker_rounds SET settled_at = ? WHERE job_id = ?`,
		now, c2.ID,
	)
	testutil.FailErr(t, "settle worker_rounds needs_decision", err)
	testutil.FailErr(t, "commit needs_decision", tx.Commit())

	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "Cancel pack with needs_decision leg", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))

	outcome := <-runDone
	if outcome.res != nil {
		t.Fatalf("aborted pack with needs_decision leg returned result %+v, want nil", outcome.res)
	}
	var failure *orchestration.RunFailure
	if !errors.As(outcome.err, &failure) || failure.Code != orchestration.RunFailureCodeStageFailed || failure.Stage != orchestration.TopologyBindStagePack {
		t.Fatalf("pack run err = %v, want *RunFailure(stage_failed, pack)", outcome.err)
	}
	gotBatch, err := rt.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", gotBatch.Status)
	}
}

func TestPackAbortStoragePreservesLegitimateCompletionThatWonFirst(t *testing.T) {
	ctx := t.Context()
	const sessionID = "coord-pack-legit-complete-wins"
	_, sqlQueue, iq, obs, rt, orch, projectDir := newStoragePackFixture(t, "pack-legit-complete-wins", sessionID)

	runDone := make(chan packOutcome, 1)
	go func() {
		res, err := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sessionID,
			Topology:  storagePackSpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		runDone <- packOutcome{res: res, err: err}
	}()

	batchID, units := awaitDispatchedPack(t, rt, obs, runDone)

	// Complete probe-0 before cancel starts.
	c1, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext 1", err)
	won, err := sqlQueue.Complete(ctx, c1, api.WorkerResult{Status: "complete", Summary: "first legitimate answer"})
	testutil.FailErr(t, "Complete 1", err)
	if !won {
		t.Fatal("Complete 1 lost claim")
	}

	var secondJobID string
	for _, u := range units {
		if u.JobID != c1.ID {
			secondJobID = u.JobID
			break
		}
	}

	// Complete probe-1 legitimately right before AbortBatch's CancelTransition runs.
	completedBeforeCancel := false
	iq.mu.Lock()
	iq.onBeforeCancel = func(c context.Context, jobID string) error {
		if jobID == secondJobID && !completedBeforeCancel {
			completedBeforeCancel = true
			claimed, cErr := sqlQueue.ClaimNext(c, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
			if cErr != nil || claimed == nil {
				t.Fatalf("ClaimNext 2 = (%+v, %v)", claimed, cErr)
			}
			w, compErr := sqlQueue.Complete(c, claimed, api.WorkerResult{Status: "complete", Summary: "second legitimate answer"})
			if compErr != nil || !w {
				t.Fatalf("Complete 2 = (%v, %v)", w, compErr)
			}
		}
		return nil
	}
	iq.mu.Unlock()

	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "Cancel racing with legitimate completion", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))
	if !completedBeforeCancel {
		t.Fatal("expected probe-1 to complete legitimately before CancelTransition")
	}

	outcome := <-runDone
	testutil.FailErr(t, "pack run must preserve legitimate completion", outcome.err)
	if outcome.res == nil || outcome.res.FinalOutput == "" || outcome.res.FinalOutput != outcome.res.StageOutputs["probe-0"] {
		t.Fatalf("pack result = %+v, want non-empty FinalOutput matching probe-0", outcome.res)
	}
	if len(outcome.res.StageOutputs) != 2 {
		t.Fatalf("StageOutputs = %+v, want 2 completed probes", outcome.res.StageOutputs)
	}
	gotBatch, err := rt.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchDone {
		t.Fatalf("batch status = %q, want done", gotBatch.Status)
	}
}

func TestPackAbortStorageRecoversAfterLostCancelAckAndExcludesMerge(t *testing.T) {
	ctx := t.Context()
	const sessionID = "coord-pack-lost-cancel-ack"
	sqlDB, sqlQueue, iq, obs, rt, orch, projectDir := newStoragePackFixture(t, "pack-lost-cancel-ack", sessionID)

	runDone := make(chan packOutcome, 1)
	go func() {
		res, err := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sessionID,
			Topology:  storagePackSpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		runDone <- packOutcome{res: res, err: err}
	}()

	batchID, units := awaitDispatchedPack(t, rt, obs, runDone)

	// Settle probe-0 legitimately; leave probe-1 open.
	c1, err := sqlQueue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext 1", err)
	won, err := sqlQueue.Complete(ctx, c1, api.WorkerResult{Status: "complete", Summary: "legitimate leg"})
	testutil.FailErr(t, "Complete 1", err)
	if !won {
		t.Fatal("Complete 1 lost claim")
	}

	var openJobID string
	for _, u := range units {
		if u.JobID != c1.ID {
			openJobID = u.JobID
			break
		}
	}

	// Commit probe-1 cancellation in SQLite, rewrite its display Summary text,
	// then drop the acknowledgment so in-memory batchCoord never records
	// markAbortCancel on the first Cancel. Recovery must still recognize the
	// genuine batch-abort win from structured ownership rather than Summary.
	lostAckErr := errors.New("lost cancel transition acknowledgment")
	lostOnce := false
	iq.mu.Lock()
	iq.onAfterCancelE = func(c context.Context, jobID string) error {
		if jobID == openJobID && !lostOnce {
			lostOnce = true
			if _, uErr := sqlDB.ExecContext(c, `UPDATE worker_jobs SET result_json = ? WHERE id = ?`,
				`{"status":"canceled","summary":"altered display text"}`, jobID); uErr != nil {
				return uErr
			}
			return lostAckErr
		}
		return nil
	}
	iq.mu.Unlock()

	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	cancelErr := orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort)
	if !errors.Is(cancelErr, lostAckErr) {
		t.Fatalf("first Cancel error = %v, want %v", cancelErr, lostAckErr)
	}

	// Retry Cancel after the lost acknowledgment; durable abort intent + stored
	// canceled job must reconcile to TopologyBatchAborted and exclude pack merge.
	testutil.FailErr(t, "retry Cancel after lost ack", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))

	outcome := <-runDone
	if outcome.res != nil {
		t.Fatalf("pack run after lost-ack abort returned result %+v, want nil (must not merge completed leg)", outcome.res)
	}
	var failure *orchestration.RunFailure
	if !errors.As(outcome.err, &failure) || failure.Code != orchestration.RunFailureCodeStageFailed || failure.Stage != orchestration.TopologyBindStagePack {
		t.Fatalf("pack run err = %v, want *RunFailure(stage_failed, pack)", outcome.err)
	}

	gotBatch, err := rt.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", gotBatch.Status)
	}
	actor := workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}
	intent, hasIntent, err := rt.Records.BatchAbortIntent(ctx, actor, batchID)
	testutil.FailErr(t, "BatchAbortIntent", err)
	if !hasIntent || intent.BatchID != batchID {
		t.Fatalf("durable abort intent = (%+v, %v), want present for %q", intent, hasIntent, batchID)
	}
	durOutcome, hasOutcome, err := rt.Records.BatchAbortOutcome(ctx, actor, batchID)
	testutil.FailErr(t, "BatchAbortOutcome", err)
	if !hasOutcome || durOutcome.Status != string(orchestration.TopologyBatchAborted) {
		t.Fatalf("durable abort outcome = (%+v, %v), want aborted", durOutcome, hasOutcome)
	}
}
