package workeroutcomes_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestUnboundedUnresolvedEffectsAbove256 proves that parent-scoped unresolved
// deliveries and pending write overlays are never silently truncated at 256,
// including after excluding an exact publishing terminal job.
func TestUnboundedUnresolvedEffectsAbove256(t *testing.T) {
	f := newLifecycleFixture(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	writeScopeJSON := `{"mode":"write"}`

	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx seed 260 effects", err)
	for i := 1; i <= 260; i++ {
		id := fmt.Sprintf("job-u-%03d", i)
		rel := fmt.Sprintf("%s/wt-%03d", enginepaths.WorkerBranchesDirName, i)
		_, err := tx.ExecContext(t.Context(),
			`INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, scope_json, workspace_path, workspace_root_id, workspace_relpath, merge_status, prompt, brief, created_at, completed_at) VALUES(?, ?, ?, 'implementer', 'complete', ?, ?, ?, ?, 'pending', 'p', 'b', ?, ?)`,
			id, f.projectID, f.parentID, writeScopeJSON, f.workspaceDir, f.rootID, rel, now, now)
		testutil.FailErr(t, "insert job "+id, err)
	}
	testutil.FailErr(t, "Commit 260 effects", tx.Commit())

	r := f.read(t)
	if len(r.PendingDeliveryJobs) != 260 {
		t.Fatalf("PendingDeliveryJobs = %d, want 260 (no LIMIT 256 truncation)", len(r.PendingDeliveryJobs))
	}
	if len(r.PendingOverlayJobs) != 260 {
		t.Fatalf("PendingOverlayJobs = %d, want 260 (no LIMIT 256 truncation)", len(r.PendingOverlayJobs))
	}
	lastID := "job-u-260"
	if !slices.Contains(r.PendingDeliveryJobs, lastID) || !slices.Contains(r.PendingOverlayJobs, lastID) {
		t.Fatalf("260th unresolved job %s was truncated", lastID)
	}
	// Excluding the first publishing job still leaves 259 deliveries including the 260th.
	ws := r.WholeSetWait("job-u-001")
	if ws.Satisfied || len(ws.OutstandingDeliveryJobs) != 259 || !slices.Contains(ws.OutstandingDeliveryJobs, lastID) {
		t.Fatalf("WholeSetWait after excluding job-u-001 = %+v, want 259 including %s", ws, lastID)
	}
}

// TestStateWorkerEnabledMissingDependenciesAndRoundByJobError verifies:
//  1. State with WorkerEnabled=true and missing dependencies returns typed
//     ReadUnknownMissingDependencies for a coordinator parent, marks
//     CountsForSession/ForSession WorkerReadUnknown=true, blocks investigate
//     and synthesis, and returns empty known for a worker child session.
//  2. A real RoundByJob lookup error inside attachOlderWorkerJobs propagates as
//     ReadUnknownReadFailed instead of silently degrading to an unbound job.
func TestStateWorkerEnabledMissingDependenciesAndRoundByJobError(t *testing.T) {
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{WorkerEnabled: true})
	coord := &api.Session{ID: "coord-1", ProjectID: "proj-1", AgentType: "coordinator"}
	r, err := state.ReadParent(t.Context(), coord)
	uerr, ok := workeroutcomes.IsReadUnknown(err)
	if !ok || uerr.Kind != workeroutcomes.ReadUnknownMissingDependencies || r.Known {
		t.Fatalf("worker-enabled State missing deps: r=%+v err=%v", r, err)
	}
	if idle, idleErr := state.WorkerCycleIdle(t.Context(), coord, ""); idle || idleErr == nil {
		t.Fatalf("WorkerCycleIdle with missing deps = (%v, %v), want (false, err)", idle, idleErr)
	}

	// CountsForSession and ForSession must surface WorkerReadUnknown and block synthesis/investigate.
	counts := state.CountsForSession(t.Context(), coord)
	full := state.ForSession(t.Context(), coord)
	if !counts.WorkerReadUnknown || !full.WorkerReadUnknown {
		t.Fatalf("expected WorkerReadUnknown=true on missing deps: counts=%+v full=%+v", counts, full)
	}
	if workeroutcomes.BatchReadyForSynthesis(full, nil, progress.Snapshot{}, false, true) {
		t.Fatal("BatchReadyForSynthesis must be false when WorkerReadUnknown is true")
	}
	sf := surface.ComputeSurfaceFacts(api.CoordinatorRunContext{}, coord, nil, full)
	if !sf.InvestigateHardBlock {
		t.Fatal("InvestigateHardBlock must be true when WorkerReadUnknown is true")
	}

	child := &api.Session{ID: "child-1", ParentSessionID: "coord-1", ProjectID: "proj-1", AgentType: "path-explorer"}
	rc, err := state.ReadParent(t.Context(), child)
	testutil.FailErr(t, "child session ReadParent", err)
	if !rc.Known || !rc.WholeSetWait("").Satisfied {
		t.Fatalf("child session without worker support must be empty known, got %+v", rc)
	}

	// Inject a real RoundByJob lookup failure for an older pending job while
	// Workers() and ReadStateSummary() succeed normally.
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "older-err-w", "c-err", "path-explorer", "read", "")
	job1 := f.enqueueAndAdmit(t, w, "job-err-1", api.WorkerStatusRunning, readScope, "", nil)
	f.settleJob(t, w, 1, job1, api.WorkerStatusComplete, "partial", api.WorkerMergeStatus(""), "", false)
	// Admit and settle ordinal 2 so LatestResult points to job2 while job1 is an
	// older pending delivery that must be resolved via RoundByJob.
	job2 := f.enqueueAndAdmit(t, w, "job-err-2", api.WorkerStatusRunning, readScope, "", nil)
	f.settleJob(t, w, 2, job2, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)

	roundErr := errors.New("sqlite io error on RoundByJob")
	roundLookupCalled := false
	rErr, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               f.tasks,
		BoundedLedger:        f.tasks.ParentReads,
		Facts: workeroutcomes.WorkerFactsPort{
			Records: f.records,
			RoundByJob: func(ctx context.Context, jobID string) (workerrecords.Round, bool, error) {
				if jobID == job1 {
					roundLookupCalled = true
					return workerrecords.Round{}, false, roundErr
				}
				return f.records.RoundByJob(ctx, jobID)
			},
		},
	})
	if !roundLookupCalled {
		t.Fatalf("expected RoundByJob to be called for older pending job %s", job1)
	}
	uerr, ok = workeroutcomes.IsReadUnknown(err)
	if !ok || uerr.Kind != workeroutcomes.ReadUnknownReadFailed || !errors.Is(err, roundErr) || rErr.Known {
		t.Fatalf("RoundByJob error must propagate as ReadUnknownReadFailed, got r=%+v err=%v", rErr, err)
	}
}

// TestUnaccountedResultIdentityPreservedAcrossNewRound proves that when round N
// is settled and unaccounted, an active round N+1 (and even a settled,
// accounted round N+1) preserves round N's exact job ID in Work, Obligations,
// and EligibilityInputs without misattributing it to round N+1.
func TestUnaccountedResultIdentityPreservedAcrossNewRound(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "multi-round", "c-mr", "path-explorer", "read", "")

	// Round 1 settles complete, delivered, but NOT accounted.
	job1 := f.enqueueAndAdmit(t, w, "job-round-1", api.WorkerStatusRunning, readScope, "", nil)
	f.settleJob(t, w, 1, job1, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)

	// Start Round 2 (running) while Round 1 is still unaccounted.
	job2 := f.enqueueAndAdmit(t, w, "job-round-2", api.WorkerStatusRunning, readScope, "", nil)
	r := f.read(t)
	if r.Work().UnaccountedCount != 1 {
		t.Fatalf("with active round 2: UnaccountedCount = %d, want 1", r.Work().UnaccountedCount)
	}
	if !slices.Equal(r.Obligations().UnaccountedJobIDs, []string{job1}) {
		t.Fatalf("with active round 2: UnaccountedJobIDs = %v, want [%s] (must not emit %s)", r.Obligations().UnaccountedJobIDs, job1, job2)
	}
	elig := r.EligibilityInputs(1, "run-1", "intent-1")
	if len(elig.LatestEffectiveOutcomes) != 1 || elig.LatestEffectiveOutcomes[0].Key.JobID != job2 ||
		!slices.Equal(elig.LatestEffectiveOutcomes[0].UnaccountedJobs, []string{job1}) {
		t.Fatalf("EligibilityInputs misattributed unaccounted job: %+v", elig.LatestEffectiveOutcomes)
	}

	// Settle and account Round 2 while Round 1 remains unaccounted.
	res2 := f.settleJob(t, w, 2, job2, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)
	_, err := f.records.AccountResult(t.Context(), f.actor, workerrecords.Op{ID: "acct-r2"}, res2)
	testutil.FailErr(t, "account round 2", err)

	r2 := f.read(t)
	if r2.Work().UnaccountedCount != 1 {
		t.Fatalf("after round 2 accounted: UnaccountedCount = %d, want 1", r2.Work().UnaccountedCount)
	}
	if !slices.Equal(r2.Obligations().UnaccountedJobIDs, []string{job1}) {
		t.Fatalf("after round 2 accounted: UnaccountedJobIDs = %v, want [%s]", r2.Obligations().UnaccountedJobIDs, job1)
	}
	elig2 := r2.EligibilityInputs(2, "run-1", "intent-1")
	if len(elig2.LatestEffectiveOutcomes) != 1 || !slices.Equal(elig2.LatestEffectiveOutcomes[0].UnaccountedJobs, []string{job1}) {
		t.Fatalf("EligibilityInputs lost earlier unaccounted job %s: %+v", job1, elig2.LatestEffectiveOutcomes)
	}
}

// TestWholeSetPriorityOverParkedSiblingAndNonTerminalExclusionGuard proves:
//  1. An actionable failed/rejected producer with a held dependent takes
//     priority (WaitInterruptPrerequisiteAction) even when an unrelated parked
//     sibling is still outstanding.
//  2. A nonterminal held-decision pending delivery can NEVER be excluded by
//     WholeSetWait(excludingJobID).
func TestWholeSetPriorityOverParkedSiblingAndNonTerminalExclusionGuard(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}

	// Unrelated parked sibling (outstanding, 0 slots).
	wParked := f.createWorker(t, "parked-sib", "c-park-sib", "path-explorer", "read", "")
	f.enqueueAndAdmit(t, wParked, "job-park-sib", api.WorkerStatusWaiting, readScope, "", nil)

	// Failed producer + held dependent.
	wProd := f.createWorker(t, "bad-prod", "c-bad-prod", "implementer", "write", "")
	prodJob := f.enqueueAndAdmit(t, wProd, "job-bad-prod", api.WorkerStatusRunning, writeScope, "wt/bad-prod", nil)
	wDep := f.createWorker(t, "stuck-dep", "", "implementer", "write", "")
	f.enqueueAndAdmit(t, wDep, "job-stuck-dep", api.WorkerStatusPending, writeScope, "wt/stuck-dep", []string{prodJob})
	f.settleJob(t, wProd, 1, prodJob, api.WorkerStatusFailed, "", api.WorkerMergeStatus(""), "", true)

	r := f.read(t)
	ws := r.WholeSetWait("")
	if ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptPrerequisiteAction || len(ws.ActionableDependents) != 1 || len(ws.OutstandingWorkers) != 1 {
		t.Fatalf("actionable prerequisite must take priority over parked sibling, got %+v", ws)
	}

	// Nonterminal held-decision pending delivery must NEVER be excluded by excludingJobID.
	f2 := newLifecycleFixture(t)
	heldID, err := f2.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: "job-held-dec", ProjectID: f2.projectID, ParentSessionID: f2.parentID,
		AgentType: "path-explorer", Status: api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &readScope,
		WorkspaceRootID: f2.rootID, WorkspacePath: f2.workspaceDir,
		Prompt: "ask", Brief: "ask",
	})
	testutil.FailErr(t, "enqueue held decision job", err)
	_, err = f2.db.ExecContext(t.Context(),
		`UPDATE worker_jobs SET status = 'held', hold_reason = 'decision', result_json = '{"status":"needs_decision"}' WHERE id = ?`, heldID)
	testutil.FailErr(t, "mark held needs_decision", err)

	r2 := f2.read(t)
	if !slices.Contains(r2.PendingDeliveryJobs, heldID) || !slices.Contains(r2.NonTerminalDeliveryJobs, heldID) {
		t.Fatalf("expected %s in PendingDeliveryJobs and NonTerminalDeliveryJobs, got pending=%v nonterm=%v",
			heldID, r2.PendingDeliveryJobs, r2.NonTerminalDeliveryJobs)
	}
	ws2 := r2.WholeSetWait(heldID)
	if ws2.Satisfied || !slices.Contains(ws2.OutstandingDeliveryJobs, heldID) {
		t.Fatalf("nonterminal held-decision job %s must NEVER be excluded by WholeSetWait: %+v", heldID, ws2)
	}
}

// TestMixedBoardIdleNamedWorkerAndUnlinkedParkedJob verifies BuildBoardSummary
// counts both named active workers and unlinked non-terminal jobs (such as an
// unlinked parked job) without double-counting jobs linked to named workers.
func TestMixedBoardIdleNamedWorkerAndUnlinkedParkedJob(t *testing.T) {
	workersSlice := api.BoardWorkersSlice{
		"workers": []api.BoardWorker{
			{Name: "idle-w", State: api.WorkerState(workerstate.Idle), LatestJobID: "job-idle"},
			{Name: "active-w", State: api.WorkerState(workerstate.Working), LatestJobID: "job-linked-run"},
		},
		"tasks": []api.WorkerTask{
			{ID: "job-idle", Status: api.WorkerStatusComplete},
			{ID: "job-linked-run", Status: api.WorkerStatusRunning},
			{ID: "job-unlinked-parked", Status: api.WorkerStatusWaiting},
		},
	}
	summary := board.BuildBoardSummary(api.BoardSnapshot{Workers: &workersSlice})
	if !strings.Contains(summary, "2 worker(s) in flight") {
		t.Fatalf("mixed board summary = %q, want 2 worker(s) in flight (1 named active + 1 unlinked parked, no double count)", summary)
	}
}

// TestRuntimeOccupiedSeparatesDeliveredDecisionFromWholeSetWait proves that
// RuntimeOccupied blocks on active/parked execution and undelivered outcomes
// (including undelivered needs_decision), clears once needs_decision is
// delivered, and leaves WholeSetWait interrupting with WaitInterruptDecision.
func TestRuntimeOccupiedSeparatesDeliveredDecisionFromWholeSetWait(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "dec-obs", "c-dec-obs", "path-explorer", "read", "")
	jobID := f.enqueueAndAdmit(t, w, "job-dec-obs", api.WorkerStatusHeld, readScope, "", nil)
	f.decisions.byChild["c-dec-obs"] = api.WorkerDecisionRequest{WorkerID: jobID, Question: "Proceed?"}
	_, err := f.db.ExecContext(t.Context(),
		`UPDATE worker_jobs SET result_json = '{"status":"needs_decision"}' WHERE id = ?`, jobID)
	testutil.FailErr(t, "set needs_decision payload", err)

	// Before delivery: both RuntimeOccupied and WholeSetWait treat it as active.
	rBefore := f.read(t)
	occBefore, err := workeroutcomes.ParentSessionRuntimeOccupied(t.Context(), f.tasks, f.projectID, f.parentID)
	testutil.FailErr(t, "ParentSessionRuntimeOccupied before", err)
	if !rBefore.RuntimeOccupied() || !occBefore {
		t.Fatal("undelivered needs_decision must keep RuntimeOccupied=true")
	}
	if ws := rBefore.WholeSetWait(""); ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptDecision {
		t.Fatalf("before delivery WholeSetWait = %+v, want WaitInterruptDecision", ws)
	}

	// After delivery: runtime is no longer occupied, but WholeSetWait still interrupts for the decision.
	testutil.FailErr(t, "deliver decision", f.queue.MarkOutcomeDelivered(t.Context(), jobID))
	rAfter := f.read(t)
	occAfter, err := workeroutcomes.ParentSessionRuntimeOccupied(t.Context(), f.tasks, f.projectID, f.parentID)
	testutil.FailErr(t, "ParentSessionRuntimeOccupied after", err)
	if rAfter.RuntimeOccupied() || occAfter {
		t.Fatal("delivered needs_decision is a task obligation, not runtime occupancy")
	}
	if ws := rAfter.WholeSetWait(""); ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptDecision {
		t.Fatalf("after delivery WholeSetWait = %+v, want WaitInterruptDecision", ws)
	}
}

type noFallbackTaskReads struct {
	*worker.TaskReads
	globalPendingCalls  int
	globalCompleteCalls int
}

func (q *noFallbackTaskReads) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	q.globalPendingCalls++
	return nil, errors.New("unexpected global ListPendingOutcomes fallback")
}

func (q *noFallbackTaskReads) ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	if slices.Contains(status, api.WorkerStatusComplete) {
		q.globalCompleteCalls++
		return nil, errors.New("unexpected global ListBySession(complete) fallback")
	}
	return q.TaskReads.ListBySession(ctx, projectID, sessionID, status...)
}

// TestTaskReadsAutomaticBoundedGenerationReads proves that actual TaskReads
// composition (without explicit BoundedLedger or Generations fields) resolves
// bounded parent queries and parent generation fencing automatically across
// ReadParent, ShouldNudge, ParentSessionRuntimeOccupied,
// ParentSessionWorkerCycleIdle, and workeradmission.ObserveTaskDispatch.
func TestTaskReadsAutomaticBoundedGenerationReads(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}

	// Seed an unrelated parent with a pending outcome and settled history on this parent.
	otherParent := "other-parent-bounded"
	testdbseed.InsertSession(t, f.db, otherParent, f.projectID)
	otherJob, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: "other-job-bounded", ProjectID: f.projectID, ParentSessionID: otherParent,
		AgentType: "path-explorer", Status: api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &readScope,
		WorkspaceRootID: f.rootID, WorkspacePath: f.workspaceDir,
		Prompt: "other", Brief: "other",
	})
	testutil.FailErr(t, "enqueue other parent", err)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', completed_at = ? WHERE id = ?`, now, otherJob)
	testutil.FailErr(t, "complete other parent", err)

	w := f.createWorker(t, "auto-bound-w", "c-ab", "implementer", "write", "")
	j1 := f.enqueueAndAdmit(t, w, "job-ab-1", api.WorkerStatusRunning, writeScope, "wt/ab1", nil)
	f.settleJob(t, w, 1, j1, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, "chk-ab1", true)

	guarded := &noFallbackTaskReads{TaskReads: f.tasks}

	// 1. Ledger-only ReadParent resolves bounded queries AND parent generation.
	r1, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               guarded,
	})
	testutil.FailErr(t, "ReadParent ledger-only", err)
	if !r1.Known || r1.Generation == 0 || !slices.Equal(r1.PendingOverlayJobs, []string{j1}) {
		t.Fatalf("ledger-only ReadParent = %+v, want known with gen>0 and overlay [%s]", r1, j1)
	}

	// Mutate parent (admit parked round 2) and verify generation advances via TaskReads.
	f.enqueueAndAdmit(t, w, "job-ab-2", api.WorkerStatusWaiting, readScope, "", nil)
	r2, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               guarded,
	})
	testutil.FailErr(t, "ReadParent after mutation", err)
	if r2.Generation <= r1.Generation {
		t.Fatalf("expected generation to advance via TaskReads: before=%d after=%d", r1.Generation, r2.Generation)
	}

	// 2. State.ShouldNudge (without explicit BoundedLedger) uses bounded reads.
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{Workers: guarded})
	if state.ShouldNudge(t.Context(), f.parentID, f.projectID, "") {
		t.Fatal("ShouldNudge must be false while parked round 2 is outstanding")
	}

	// 3. ParentSessionRuntimeOccupied and ParentSessionWorkerCycleIdle use bounded reads.
	occ, err := workeroutcomes.ParentSessionRuntimeOccupied(t.Context(), guarded, f.projectID, f.parentID)
	testutil.FailErr(t, "ParentSessionRuntimeOccupied", err)
	if !occ {
		t.Fatal("expected RuntimeOccupied=true for parked round 2")
	}
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(t.Context(), guarded, f.projectID, f.parentID, "")
	testutil.FailErr(t, "ParentSessionWorkerCycleIdle", err)
	if idle {
		t.Fatal("expected WorkerCycleIdle=false for parked round 2")
	}

	// 4. workeradmission.ObserveTaskDispatch uses bounded reads and sees 0 occupied slots + non-idle.
	gc := &oar.GuardContext{Invocation: oar.InvocationFacts{Tool: "task"}}
	sess := &api.Session{ID: f.parentID, ProjectID: f.projectID, WorkspacePath: f.workspaceDir, AgentType: "coordinator"}
	err = workeradmission.ObserveTaskDispatch(
		t.Context(),
		workeradmission.WorkerCycleGuardDeps{Workers: guarded},
		sess,
		workeradmission.TaskIdentity{AgentType: "path-explorer", Scope: readScope},
		gc,
	)
	testutil.FailErr(t, "ObserveTaskDispatch", err)
	if gc.Workers.ActiveWorkerCount != 0 || gc.Workers.WorkersIdle {
		t.Fatalf("ObserveTaskDispatch = active:%d idle:%v, want active=0 (parked) idle=false",
			gc.Workers.ActiveWorkerCount, gc.Workers.WorkersIdle)
	}

	if guarded.globalPendingCalls != 0 || guarded.globalCompleteCalls != 0 {
		t.Fatalf("SQLQueue fell back to global scans: pending=%d complete=%d",
			guarded.globalPendingCalls, guarded.globalCompleteCalls)
	}
}

// A coordinator's reading in which one job could not be read is unknown; it
// never reports a dependent as blocked by a producer that still runs.
func TestAnUnreadJobMakesTheReadingUnknown(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	producer := f.createWorker(t, "producer", "c-producer", "path-explorer", "read", "")
	producerJob := f.enqueueAndAdmit(t, producer, "job-producer", api.WorkerStatusRunning, readScope, "", nil)
	dependent := f.createWorker(t, "dependent", "", "path-explorer", "read", "")
	f.enqueueAndAdmit(t, dependent, "job-dependent", api.WorkerStatusPending, readScope, "", []string{producerJob})

	for nth, fired := 1, true; fired; nth++ {
		database := &testdbfixture.FailOnce{Handle: f.db}
		req := workeroutcomes.ReadParentRequest{
			ProjectID: f.projectID, CoordinatorSessionID: f.parentID, WorkerEnabled: true,
			Ledger: worker.NewSQLServices(database, 1).Tasks, BoundedLedger: f.tasks.ParentReads,
			Facts: workeroutcomes.WorkerFactsPort{Records: f.records, Decisions: f.decisions},
		}
		var reading workeroutcomes.ParentReading
		var err error
		database.During("FROM worker_jobs", nth, func() { reading, err = workeroutcomes.ReadParent(t.Context(), req) })
		if fired = database.Fired(); fired {
			if unknown, ok := workeroutcomes.IsReadUnknown(err); !ok || unknown.Kind != workeroutcomes.ReadUnknownReadFailed || reading.Known {
				t.Fatalf("read %d failed: reading=%+v err=%v", nth, reading, err)
			}
			continue
		}
		testutil.FailErr(t, "read with a working store", err)
		held := 0
		for _, w := range reading.Workers {
			if w.Prerequisite.Held {
				held++
				if !w.Prerequisite.HasActiveProducer || w.Prerequisite.ActionableFailure {
					t.Fatalf("dependent of a running producer: %+v", w.Prerequisite)
				}
			}
		}
		if held != 1 {
			t.Fatalf("held workers = %d in %+v", held, reading.Workers)
		}
	}
}
