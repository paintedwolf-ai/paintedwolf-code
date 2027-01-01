package workeroutcomes_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubChildDecisions struct {
	byChild map[string]api.WorkerDecisionRequest
	err     error
}

func (s *stubChildDecisions) Get(_ context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error) {
	if s.err != nil {
		return api.WorkerDecisionRequest{}, false, s.err
	}
	d, ok := s.byChild[childSessionID]
	return d, ok, nil
}

type failingLedger struct {
	workeroutcomes.CycleLedger
	listErr    error
	pendingErr error
	// failRead is the job read that fails, counted from 1; 0 fails none.
	failRead int
	reads    int
}

func (f *failingLedger) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	f.reads++
	if f.reads == f.failRead {
		return nil, false, errors.New("sqlite busy")
	}
	return f.CycleLedger.ReadTask(ctx, id)
}

func (f *failingLedger) ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.CycleLedger.ListBySession(ctx, projectID, sessionID, status...)
}

func (f *failingLedger) ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	if f.pendingErr != nil {
		return nil, f.pendingErr
	}
	return f.CycleLedger.ListPendingOutcomesForParent(ctx, projectID, parentSessionID)
}

type lifecycleFixture struct {
	db           *db.Store
	queue        *worker.SQLQueue
	tasks        *worker.TaskReads
	records      *workerrecords.Store
	decisions    *stubChildDecisions
	approvals    map[string]bool
	recovery     map[string]workerstate.RecoveryCause
	projectID    string
	parentID     string
	workspaceDir string
	rootID       string
	actor        workerrecords.Actor
}

func newLifecycleFixture(t *testing.T) *lifecycleFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "workeroutcomes-lifecycle.db")
	projectID := testdbseed.DefaultProjectID
	parentID := "parent-coord"
	workspaceDir := t.TempDir()
	rootID := testdbseed.InsertProjectRoot(t, sqlDB, projectID, workspaceDir)
	testdbseed.InsertSession(t, sqlDB, parentID, projectID)

	svcs := worker.NewSQLServices(sqlDB, 8)
	return &lifecycleFixture{
		db:           sqlDB,
		queue:        svcs.Queue,
		tasks:        svcs.Tasks,
		records:      workerrecords.New(sqlDB),
		decisions:    &stubChildDecisions{byChild: map[string]api.WorkerDecisionRequest{}},
		approvals:    map[string]bool{},
		recovery:     map[string]workerstate.RecoveryCause{},
		projectID:    projectID,
		parentID:     parentID,
		workspaceDir: workspaceDir,
		rootID:       rootID,
		actor: workerrecords.Actor{
			SessionID:   parentID,
			Role:        workerrecords.RoleCoordinator,
			PrincipalID: parentID,
		},
	}
}

func (f *lifecycleFixture) ensureChild(t *testing.T, childID string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := f.db.ExecContext(t.Context(), `INSERT OR IGNORE INTO sessions (
		id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode
	) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?, NULL)`,
		childID, f.projectID, f.parentID, now, now, now, f.parentID)
	testutil.FailErr(t, "seed child session "+childID, err)
}

func (f *lifecycleFixture) createWorker(t *testing.T, name, childID, agentType, scopeMode, legID string) workerrecords.Worker {
	t.Helper()
	if childID != "" {
		f.ensureChild(t, childID)
	}
	delegationID := ""
	if legID != "" {
		delegationID = "del-" + legID
	}
	rec, err := f.records.CreateWorker(t.Context(), f.actor, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name:           name,
		ChildSessionID: childID,
		AgentType:      agentType,
		ScopeMode:      scopeMode,
		DelegationID:   delegationID,
		LegID:          legID,
	})
	testutil.FailErr(t, "create worker "+name, err)
	return workerrecords.Worker{
		ID:             rec.WorkerID,
		Name:           rec.Name,
		ChildSessionID: childID,
		AgentType:      agentType,
		ScopeMode:      scopeMode,
		LegID:          legID,
	}
}

func (f *lifecycleFixture) enqueueAndAdmit(t *testing.T, w workerrecords.Worker, jobID string, status api.WorkerStatus, scope api.TaskScope, workspaceRoot string, after []string) string {
	t.Helper()
	childID := w.ChildSessionID
	if len(after) > 0 {
		childID = ""
	}
	holdReason := ""
	if status == api.WorkerStatusHeld {
		holdReason = string(workerstate.HeldForDecision)
	}
	id, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID:              jobID,
		ProjectID:       f.projectID,
		ParentSessionID: f.parentID,
		ChildSessionID:  childID,
		AgentType:       w.AgentType,
		Status:          status,
		HoldReason:      holdReason,
		ExecutionTarget: api.ExecutionTargetLocal,
		Scope:           &scope,
		WorkspaceRootID: f.rootID,
		WorkspacePath:   f.workspaceDir,
		Prompt:          "synthetic task",
		Brief:           "synthetic brief",
		AfterWorkers:    after,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	if status != api.WorkerStatusPending {
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = ?1, hold_reason = iif(?1 = 'held', 'decision', '') WHERE id = ?2`, string(status), id)
		testutil.FailErr(t, "set status "+jobID, err)
	}
	if workspaceRoot != "" {
		rel := enginepaths.WorkerBranchesDirName + "/" + strings.TrimPrefix(workspaceRoot, "/")
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = ? WHERE id = ?`, rel, id)
		testutil.FailErr(t, "set workspace_relpath "+jobID, err)
	}
	_, err = f.records.AdmitRound(t.Context(), f.actor, workerrecords.Op{ID: "admit-" + id}, w.ID, workerrecords.RoundSpec{
		JobID:           id,
		ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round "+id, err)
	return id
}

func (f *lifecycleFixture) settleJob(t *testing.T, w workerrecords.Worker, ordinal int64, jobID string, status api.WorkerStatus, legStatus string, mergeStatus api.WorkerMergeStatus, checkpointID string, deliver bool) string {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	resultID := "res-" + jobID
	var resJSON *string
	if legStatus != "" {
		raw, err := json.Marshal(api.WorkerResult{
			Status:           string(status),
			Summary:          "synthetic outcome",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus), Brief: "synthetic"},
		})
		testutil.FailErr(t, "marshal result", err)
		s := string(raw)
		resJSON = &s
	}
	_, err := f.db.ExecContext(t.Context(),
		`UPDATE worker_jobs SET status = ?, hold_reason = '', merge_status = ?, result_json = ?, completed_at = ? WHERE id = ?`,
		string(status), string(mergeStatus), resJSON, now, jobID)
	testutil.FailErr(t, "update worker_jobs terminal "+jobID, err)

	_, err = f.db.ExecContext(t.Context(),
		`INSERT INTO worker_results(id, worker_job_id, status, result_json, error, created_at) VALUES(?, ?, ?, ?, '', ?)`,
		resultID, jobID, string(status), resJSON, now)
	testutil.FailErr(t, "insert worker_results "+jobID, err)

	_, err = f.db.ExecContext(t.Context(),
		`UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE worker_id = ? AND ordinal = ?`,
		now, checkpointID, w.ID, ordinal)
	testutil.FailErr(t, "settle worker_rounds "+jobID, err)

	if deliver {
		testutil.FailErr(t, "mark outcome delivered "+jobID, f.queue.MarkOutcomeDelivered(t.Context(), jobID))
	}
	return resultID
}

func (f *lifecycleFixture) read(t *testing.T) workeroutcomes.ParentReading {
	t.Helper()
	reading, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               f.tasks,
		Facts: workeroutcomes.WorkerFactsPort{
			Records:   f.records,
			Decisions: f.decisions,
			Readiness: func(_ context.Context, _ workerrecords.Actor, workerID string) (workerstate.RecoveryCause, error) {
				return f.recovery[workerID], nil
			},
			ApprovalWait: func(_ context.Context, childID string) (bool, error) {
				return f.approvals[childID], nil
			},
		},
	})
	testutil.FailErr(t, "ReadParent", err)
	return reading
}

// TestParentReadingExecutionAndAskingStates covers runnable, approval-wait,
// parked-watch, and asking/held-decision rows of the architecture.md table.
func TestParentReadingExecutionAndAskingStates(t *testing.T) {
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}

	t.Run("runnable_pending_running_approval_parked", func(t *testing.T) {
		f := newLifecycleFixture(t)
		wQueued := f.createWorker(t, "queued", "c-q", "path-explorer", "read", "")
		wRunning := f.createWorker(t, "running", "c-r", "implementer", "write", "")
		wApproval := f.createWorker(t, "approval", "c-a", "implementer", "write", "")
		wParked := f.createWorker(t, "parked", "c-p", "path-explorer", "read", "")

		f.enqueueAndAdmit(t, wQueued, "job-q", api.WorkerStatusPending, readScope, "", nil)
		f.enqueueAndAdmit(t, wRunning, "job-r", api.WorkerStatusRunning, writeScope, "wt/r", nil)
		f.enqueueAndAdmit(t, wApproval, "job-a", api.WorkerStatusRunning, writeScope, "wt/a", nil)
		f.approvals["c-a"] = true
		f.enqueueAndAdmit(t, wParked, "job-p", api.WorkerStatusWaiting, readScope, "", nil)

		r := f.read(t)
		work := r.Work()
		capProj := r.Capacity()
		ws := r.WholeSetWait("")

		if !r.Known || r.Generation == 0 {
			t.Fatalf("expected known reading with generation > 0, got known=%v gen=%d", r.Known, r.Generation)
		}
		if work.OutstandingCount != 4 || work.QueuedCount != 1 || work.RunningCount != 1 || work.ApprovalWaitCount != 1 || work.ParkedCount != 1 {
			t.Fatalf("work projection = %+v", work)
		}
		// Parked worker occupies 0 slots while remaining outstanding.
		if capProj.OccupiedSlots != 3 || capProj.OccupiedReadSlots != 1 || capProj.OccupiedWriteSlots != 2 {
			t.Fatalf("capacity projection = %+v, want 3 total (1 read, 2 write) with parked=0", capProj)
		}
		if ws.Satisfied || len(ws.OutstandingWorkers) != 4 {
			t.Fatalf("whole-set projection = %+v, want unsatisfied with 4 outstanding", ws)
		}
	})

	t.Run("parked_only_occupies_zero_slots_blocks_whole_set_C4", func(t *testing.T) {
		f := newLifecycleFixture(t)
		wParked := f.createWorker(t, "rev-C4", "c-c4", "path-explorer", "read", "")
		f.enqueueAndAdmit(t, wParked, "job-c4", api.WorkerStatusWaiting, readScope, "", nil)

		r := f.read(t)
		if r.Capacity().OccupiedSlots != 0 {
			t.Fatalf("parked worker occupied %d slots, want 0", r.Capacity().OccupiedSlots)
		}
		if r.Work().ParkedCount != 1 || r.Work().OutstandingCount != 1 {
			t.Fatalf("work = %+v, want parked=1 outstanding=1", r.Work())
		}
		if r.WholeSetWait("").Satisfied {
			t.Fatal("parked watch must block whole-set settlement even with 0 occupied slots")
		}
	})

	t.Run("asking_including_held_decision_interrupts_for_decision", func(t *testing.T) {
		f := newLifecycleFixture(t)
		wAsk := f.createWorker(t, "asker", "c-ask", "path-explorer", "read", "")
		jobID := f.enqueueAndAdmit(t, wAsk, "job-ask", api.WorkerStatusHeld, readScope, "", nil)
		f.decisions.byChild["c-ask"] = api.WorkerDecisionRequest{WorkerID: jobID, Question: "Proceed?"}

		r := f.read(t)
		if r.Capacity().OccupiedSlots != 0 {
			t.Fatalf("asking worker occupied %d slots, want 0", r.Capacity().OccupiedSlots)
		}
		if r.Work().AskingCount != 1 || r.Work().HeldOnPrerequisiteCount != 0 {
			t.Fatalf("held decision misclassified: %+v", r.Work())
		}
		ws := r.WholeSetWait("")
		if ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptDecision || len(ws.AskingWorkers) != 1 {
			t.Fatalf("whole-set = %+v, want InterruptReason=decision_pending", ws)
		}
	})
}

// TestParentReadingPrerequisitesAndDeliveryExclusion covers prerequisite holds,
// failed-producer actionability, and narrow terminal delivery exclusion.
func TestParentReadingPrerequisitesAndDeliveryExclusion(t *testing.T) {
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}

	t.Run("held_on_prerequisite_vs_actionable_producer_failure", func(t *testing.T) {
		f := newLifecycleFixture(t)
		wProd := f.createWorker(t, "producer", "c-prod", "implementer", "write", "")
		prodJob := f.enqueueAndAdmit(t, wProd, "job-prod", api.WorkerStatusRunning, writeScope, "wt/prod", nil)
		wDep := f.createWorker(t, "dependent", "", "implementer", "write", "")
		f.enqueueAndAdmit(t, wDep, "job-dep", api.WorkerStatusPending, writeScope, "wt/dep", []string{prodJob})

		// While producer is running: dependent is excluded from runnable/slots; producer counts.
		r := f.read(t)
		if r.Work().HeldOnPrerequisiteCount != 1 || r.Work().RunnableCount != 1 || r.Work().ActionablePrerequisiteCount != 0 {
			t.Fatalf("with active producer: work = %+v", r.Work())
		}
		if r.Capacity().OccupiedSlots != 1 {
			t.Fatalf("non-running prerequisite must not occupy a slot: cap = %+v", r.Capacity())
		}
		if ws := r.WholeSetWait(""); ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptNone {
			t.Fatalf("with active producer: whole-set = %+v", ws)
		}

		// Producer fails without ready output: dependent must surface actionable producer disposition, never deadlock.
		f.settleJob(t, wProd, 1, prodJob, api.WorkerStatusFailed, "", api.WorkerMergeStatus(""), "", true)
		r = f.read(t)
		if r.Work().HeldOnPrerequisiteCount != 1 || r.Work().ActionablePrerequisiteCount != 1 || r.Work().RunnableCount != 0 {
			t.Fatalf("with failed producer: work = %+v", r.Work())
		}
		ws := r.WholeSetWait("")
		if ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptPrerequisiteAction || len(ws.ActionableDependents) != 1 {
			t.Fatalf("failed producer must prompt prerequisite action, got %+v", ws)
		}
	})

	t.Run("work_held_by_a_paused_run_is_outstanding", func(t *testing.T) {
		f := newLifecycleFixture(t)
		done := f.createWorker(t, "done", "c-done", "path-explorer", "read", "")
		finished := f.enqueueAndAdmit(t, done, "job-done", api.WorkerStatusRunning, readScope, "", nil)
		f.settleJob(t, done, 1, finished, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)
		again := f.createWorker(t, "again", "c-again", "path-explorer", "read", "")
		held := f.enqueueAndAdmit(t, again, "job-again", api.WorkerStatusHeld, readScope, "", nil)
		for _, reason := range []workerstate.HoldReason{workerstate.HeldByPause} {
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET hold_reason = ? WHERE id = ?`, string(reason), held)
			testutil.FailErr(t, "set the hold", err)
			r := f.read(t)
			if ws := r.WholeSetWait(""); ws.Satisfied || ws.InterruptReason != workeroutcomes.WaitInterruptNone {
				t.Errorf("held for %s: whole-set = %+v, want it to stay open", reason, ws)
			}
			work := r.Work()
			wantPaused := reason == workerstate.HeldByPause
			wantQueued := 0
			if !wantPaused {
				wantQueued = 1
			}
			var gotPaused bool
			for _, w := range r.Workers {
				if w.Key.WorkerID == again.ID {
					gotPaused = w.Reason == workerstate.ReasonRunPaused
				}
			}
			if work.OutstandingCount != 1 || work.HeldOnPrerequisiteCount != 0 || work.QueuedCount != wantQueued || gotPaused != wantPaused {
				t.Errorf("held for %s: work = %+v gotPaused = %t wantPaused = %t", reason, work, gotPaused, wantPaused)
			}
		}
		f.settleJob(t, again, 1, held, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)
		if ws := f.read(t).WholeSetWait(""); !ws.Satisfied {
			t.Errorf("after the held work ended: whole-set = %+v, want it satisfied", ws)
		}
	})

	t.Run("terminal_delivery_outstanding_and_narrow_exclusion_never_erases_successor", func(t *testing.T) {
		f := newLifecycleFixture(t)
		w := f.createWorker(t, "worker-1", "c-1", "path-explorer", "read", "")
		job1 := f.enqueueAndAdmit(t, w, "job-ord-1", api.WorkerStatusRunning, readScope, "", nil)
		f.settleJob(t, w, 1, job1, api.WorkerStatusComplete, "partial", api.WorkerMergeStatus(""), "", false)

		// Delivery outstanding: WholeSetWait("") is unsatisfied; exact terminal exclusion satisfies.
		r := f.read(t)
		if r.WholeSetWait("").Satisfied {
			t.Fatal("pending terminal delivery must remain outstanding")
		}
		if !r.WholeSetWait(job1).Satisfied {
			t.Fatal("exact publishing terminal job exclusion should satisfy when no successor exists")
		}

		// Start ordinal 2 (parked) while ordinal 1 delivery is still pending.
		job2 := f.enqueueAndAdmit(t, w, "job-ord-2", api.WorkerStatusWaiting, readScope, "", nil)
		r = f.read(t)
		if r.WholeSetWait(job1).Satisfied {
			t.Fatalf("excluding publishing terminal job %s must NOT erase active successor %s", job1, job2)
		}
		if r.WholeSetWait(job2).Satisfied {
			t.Fatalf("non-terminal job %s must NOT be excluded", job2)
		}
	})
}

// TestParentReadingOverlaysAndTerminalDispositions covers older unresolved
// overlays alongside new rounds, shelved separation, and idle dispositions.
func TestParentReadingOverlaysAndTerminalDispositions(t *testing.T) {
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}

	t.Run("older_outstanding_overlay_alongside_new_round_and_shelved_separation", func(t *testing.T) {
		f := newLifecycleFixture(t)
		w := f.createWorker(t, "writer", "c-w", "implementer", "write", "")
		job1 := f.enqueueAndAdmit(t, w, "job-w-1", api.WorkerStatusRunning, writeScope, "wt/w1", nil)
		res1 := f.settleJob(t, w, 1, job1, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, "chk-1", true)

		// Start ordinal 2 while ordinal 1's overlay is still pending promotion.
		job2 := f.enqueueAndAdmit(t, w, "job-w-2", api.WorkerStatusRunning, writeScope, "wt/w2", nil)
		r := f.read(t)
		if !slices.Equal(r.PendingOverlayJobs, []string{job1}) {
			t.Fatalf("older pending overlay lost alongside new round %s: %v", job2, r.PendingOverlayJobs)
		}
		if !r.Obligations().HasUnresolvedOverlays {
			t.Fatal("expected Obligations().HasUnresolvedOverlays = true")
		}
		if got := r.WakeableOverlayJobs(); len(got) != 0 {
			t.Fatalf("changes of a worker carrying on wait on the coordinator: %v", got)
		}

		// Settle ordinal 2 with no changes, account both; ordinal 1 overlay still pending.
		f.settleJob(t, w, 2, job2, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)
		r = f.read(t)
		if got := r.WakeableOverlayJobs(); !slices.Equal(got, []string{job1}) {
			t.Fatalf("changes waiting on the coordinator = %v, want %s", got, job1)
		}
		if !r.WholeSetWait("").Satisfied {
			t.Fatal("execution should be idle once round 2 settles")
		}
		if !slices.Equal(r.PendingOverlayJobs, []string{job1}) {
			t.Fatalf("older pending overlay = %v, want [%s]", r.PendingOverlayJobs, job1)
		}

		// Shelve ordinal 1's overlay through the real operation (leaving merge_status = 'pending'):
		// must NOT count as pending promotion or wake the coordinator.
		_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "shelve-1"}, res1, workerrecords.Change{
			State: workerrecords.ChangeShelved, ShelveReason: "deferred to follow-up",
		})
		testutil.FailErr(t, "shelve change", err)
		r = f.read(t)
		if r.Work().PendingOverlayCount != 0 || r.Work().ShelvedOverlayCount != 1 {
			t.Fatalf("shelved overlay should not count as pending promotion: work=%+v", r.Work())
		}
		if got := r.WakeableOverlayJobs(); len(got) != 0 {
			t.Fatalf("shelved overlay should not wake coordinator: %v", got)
		}
		if len(r.PendingOverlayJobs) != 0 {
			t.Fatalf("shelved overlay should not be in PendingOverlayJobs: %v", r.PendingOverlayJobs)
		}
	})

	t.Run("idle_accounted_partial_failed_planned_closed", func(t *testing.T) {
		f := newLifecycleFixture(t)
		wPartial := f.createWorker(t, "partial-w", "c-part", "path-explorer", "read", "")
		jPart := f.enqueueAndAdmit(t, wPartial, "job-part", api.WorkerStatusRunning, readScope, "", nil)
		resPart := f.settleJob(t, wPartial, 1, jPart, api.WorkerStatusComplete, "partial", api.WorkerMergeStatus(""), "", true)
		_, err := f.records.AccountResult(t.Context(), f.actor, workerrecords.Op{ID: "acct-part"}, resPart)
		testutil.FailErr(t, "account partial", err)

		wFailed := f.createWorker(t, "failed-w", "c-fail", "path-explorer", "read", "")
		jFail := f.enqueueAndAdmit(t, wFailed, "job-fail", api.WorkerStatusRunning, readScope, "", nil)
		f.settleJob(t, wFailed, 1, jFail, api.WorkerStatusFailed, "", api.WorkerMergeStatus(""), "", true)

		wPlanned := f.createWorker(t, "planned-w", "", "path-explorer", "read", "leg-1")
		_ = wPlanned

		wClosed := f.createWorker(t, "closed-w", "c-closed", "path-explorer", "read", "")
		_, err = f.records.Close(t.Context(), f.actor, workerrecords.Op{ID: "close-w"}, wClosed.ID, "done")
		testutil.FailErr(t, "close worker", err)

		r := f.read(t)
		if !r.WholeSetWait("").Satisfied {
			t.Fatalf("expected idle whole-set for accounted partial/failed/planned/closed, got %+v", r.WholeSetWait(""))
		}
		if r.Work().IdlePartialOrFailedCount != 2 {
			t.Fatalf("IdlePartialOrFailedCount = %d, want 2", r.Work().IdlePartialOrFailedCount)
		}
		for _, w := range r.Workers {
			switch w.Key.WorkerName {
			case "partial-w":
				if !w.Reusable || w.OutcomeStatus != "partial" || !w.Accounted {
					t.Fatalf("partial worker state lost: %+v", w)
				}
			case "closed-w":
				if w.Reusable || !w.Closed {
					t.Fatalf("closed worker must not be reusable: %+v", w)
				}
			}
		}
	})
}

// TestParentReadingUnknownAndNonWorkerBoundaries covers typed unknown returns
// on missing dependencies, failed reads, and recovery, plus empty non-worker
// sessions.
func TestParentReadingUnknownAndNonWorkerBoundaries(t *testing.T) {
	t.Run("unknown_on_failed_read_missing_deps_recovery_and_empty_without_worker_support", func(t *testing.T) {
		// Missing dependencies for worker-enabled session -> typed unknown.
		r, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
			ProjectID:            testdbseed.DefaultProjectID,
			CoordinatorSessionID: "parent-enabled",
			WorkerEnabled:        true,
		})
		uerr, ok := workeroutcomes.IsReadUnknown(err)
		if !ok || uerr.Kind != workeroutcomes.ReadUnknownMissingDependencies || r.Known || r.WholeSetWait("").Satisfied {
			t.Fatalf("missing deps: r=%+v err=%v", r, err)
		}

		// Known session without worker support -> empty known reading.
		r, err = workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
			ProjectID:            testdbseed.DefaultProjectID,
			CoordinatorSessionID: "session-no-workers",
			WorkerEnabled:        false,
		})
		testutil.FailErr(t, "non-worker session", err)
		if !r.Known || !r.WholeSetWait("").Satisfied {
			t.Fatalf("non-worker session must be empty known, got %+v", r)
		}

		// Failed read -> typed unknown, never satisfied.
		f := newLifecycleFixture(t)
		r, err = workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
			ProjectID:            f.projectID,
			CoordinatorSessionID: f.parentID,
			WorkerEnabled:        true,
			Ledger:               &failingLedger{CycleLedger: f.tasks, listErr: errors.New("sqlite busy")},
		})
		uerr, ok = workeroutcomes.IsReadUnknown(err)
		if !ok || uerr.Kind != workeroutcomes.ReadUnknownReadFailed || r.Known || r.WholeSetWait("").Satisfied {
			t.Fatalf("failed read must return typed unknown, got r=%+v err=%v", r, err)
		}

		// Recovery required -> typed unknown, never satisfied.
		wRec := f.createWorker(t, "recovering-w", "c-rec", "implementer", "write", "")
		f.recovery[wRec.ID] = workerstate.RecoveryNeeded
		r, err = workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
			ProjectID:            f.projectID,
			CoordinatorSessionID: f.parentID,
			WorkerEnabled:        true,
			Ledger:               f.tasks,
			Facts: workeroutcomes.WorkerFactsPort{
				Records: f.records,
				Readiness: func(_ context.Context, _ workerrecords.Actor, workerID string) (workerstate.RecoveryCause, error) {
					return f.recovery[workerID], nil
				},
			},
		})
		uerr, ok = workeroutcomes.IsReadUnknown(err)
		if !ok || uerr.Kind != workeroutcomes.ReadUnknownRecoveryRequired || r.Known || r.WholeSetWait("").Satisfied {
			t.Fatalf("recovery required must return typed unknown, got r=%+v err=%v", r, err)
		}
	})
}

// TestStaleReaderRacingNewOrdinalAndRollbackAtomicity proves:
//  1. A stale reader's observed generation is strictly invalidated when a new
//     ordinal starts while an older result is publishing.
//  2. A rolled-back transaction leaves neither a changed fact, a bumped
//     generation, nor a phantom delivery.
func TestStaleReaderRacingNewOrdinalAndRollbackAtomicity(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "racer", "c-racer", "path-explorer", "read", "")
	job1 := f.enqueueAndAdmit(t, w, "job-race-1", api.WorkerStatusRunning, readScope, "", nil)
	f.settleJob(t, w, 1, job1, api.WorkerStatusComplete, "partial", api.WorkerMergeStatus(""), "", false)

	// Stale reader observes generation G1 while only job1 (pending delivery) exists.
	stale := f.read(t)
	if !stale.WholeSetWait(job1).Satisfied {
		t.Fatal("stale reading before ordinal 2 should satisfy with exact exclusion of job1")
	}
	genBefore := stale.Generation

	// Concurrent writer admits ordinal 2 (running) while job1 is still publishing.
	job2 := f.enqueueAndAdmit(t, w, "job-race-2", api.WorkerStatusRunning, readScope, "", nil)

	// Fresh read observes generation > genBefore, and excluding job1 cannot erase job2.
	fresh := f.read(t)
	if fresh.Generation <= genBefore {
		t.Fatalf("expected generation to advance after ordinal 2 admission: before=%d after=%d", genBefore, fresh.Generation)
	}
	if fresh.WholeSetWait(job1).Satisfied {
		t.Fatalf("excluding %s must not erase new ordinal %s", job1, job2)
	}

	// Prove transaction rollback leaves neither a changed fact, a bumped generation,
	// nor a phantom delivery.
	genPreRollback, err := f.tasks.ParentGeneration(t.Context(), f.parentID)
	testutil.FailErr(t, "ParentGeneration pre-rollback", err)

	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx", err)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(t.Context(),
		`UPDATE worker_results SET delivered_at = ? WHERE worker_job_id = ?`, now, job1)
	testutil.FailErr(t, "mark phantom delivery in tx", err)
	_, err = tx.ExecContext(t.Context(),
		`UPDATE worker_jobs SET status = 'complete', completed_at = ? WHERE id = ?`, now, job2)
	testutil.FailErr(t, "update job2 in tx", err)
	inTxGen, err := db.New(tx).GetWorkerParentGeneration(t.Context(), f.parentID)
	testutil.FailErr(t, "GetWorkerParentGeneration in tx", err)
	if inTxGen <= genPreRollback {
		t.Fatalf("expected generation bump inside tx: pre=%d inTx=%d", genPreRollback, inTxGen)
	}
	testutil.FailErr(t, "Rollback", tx.Rollback())

	genPostRollback, err := f.tasks.ParentGeneration(t.Context(), f.parentID)
	testutil.FailErr(t, "ParentGeneration post-rollback", err)
	if genPostRollback != genPreRollback {
		t.Fatalf("rollback leaked generation bump: pre=%d post=%d", genPreRollback, genPostRollback)
	}
	afterRollback := f.read(t)
	if !slices.Contains(afterRollback.PendingDeliveryJobs, job1) {
		t.Fatalf("rollback created phantom delivery for %s: pending=%v", job1, afterRollback.PendingDeliveryJobs)
	}
	if afterRollback.WholeSetWait(job1).Satisfied {
		t.Fatalf("rollback leaked terminal state for %s", job2)
	}

	// EligibilityInputs carries generation, progress version, run, and intent cleanly.
	elig := afterRollback.EligibilityInputs(7, "run-42", "intent-9")
	if elig.WorkerGeneration != genPostRollback || elig.ProgressVersion != 7 || elig.RunID != "run-42" || elig.IntentID != "intent-9" {
		t.Fatalf("EligibilityInputs metadata mismatch: %+v", elig)
	}
}

// mutatingLedger changes its parent's workers while a reading asks for the generation.
type mutatingLedger struct {
	workeroutcomes.CycleLedger
	onCall func(call int)
	calls  int
}

func (m *mutatingLedger) ParentGeneration(ctx context.Context, parentID string) (int64, error) {
	m.calls++
	m.onCall(m.calls)
	return m.CycleLedger.ParentGeneration(ctx, parentID)
}

// TestTornReadExhaustionReturnsTypedUnknownThenRecovers proves that when
// concurrent mutations advance the parent generation on every read attempt
// (including admitting a new worker on the final attempt), ReadParent returns
// a typed unknown error (never a stale empty reading stamped with genAfter),
// and a subsequent stable rescan observes the newly admitted worker.
func TestTornReadExhaustionReturnsTypedUnknownThenRecovers(t *testing.T) {
	f := newLifecycleFixture(t)
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "late-admit", "c-late", "path-explorer", "read", "")

	// Every even call is the post-read verification check; mutate on each one
	// so every attempt tears, admitting a running worker on the final tear.
	mutator := &mutatingLedger{
		CycleLedger: f.tasks,
		onCall: func(call int) {
			switch call {
			case 2:
				f.createWorker(t, "churn-1", "c-ch1", "path-explorer", "read", "")
			case 4:
				f.createWorker(t, "churn-2", "c-ch2", "path-explorer", "read", "")
			case 6:
				f.enqueueAndAdmit(t, w, "job-late-1", api.WorkerStatusRunning, readScope, "", nil)
			}
		},
	}

	torn, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               mutator,
		Facts:                workeroutcomes.WorkerFactsPort{Records: f.records},
	})
	uerr, ok := workeroutcomes.IsReadUnknown(err)
	if !ok || uerr.Kind != workeroutcomes.ReadUnknownReadFailed || !errors.Is(err, workeroutcomes.ErrTornWorkerRead) {
		t.Fatalf("torn read must return typed ErrTornWorkerRead unknown, got r=%+v err=%v", torn, err)
	}
	if torn.Known || torn.WholeSetWait("").Satisfied {
		t.Fatalf("torn read must never report known/satisfied, got %+v", torn)
	}

	// Stable rescan succeeds and sees the newly admitted worker.
	stable := f.read(t)
	if !stable.Known || stable.WholeSetWait("").Satisfied || stable.Work().RunningCount != 1 {
		t.Fatalf("stable rescan after tear = %+v, want known with 1 running worker", stable)
	}
}

// TestBoundedParentReadIgnoresHistoryAndUnrelatedParents: settled history and
// another parent's pending outcome stay out of the reading, and an older
// unresolved overlay of this parent stays in it.
func TestBoundedParentReadIgnoresHistoryAndUnrelatedParents(t *testing.T) {
	f := newLifecycleFixture(t)
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}

	// Seed an unrelated parent with pending outcomes and pending overlays.
	otherParent := "other-parent"
	testdbseed.InsertSession(t, f.db, otherParent, f.projectID)
	otherJob, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: "other-pending-job", ProjectID: f.projectID, ParentSessionID: otherParent,
		AgentType: "path-explorer", Status: api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &readScope,
		WorkspaceRootID: f.rootID, WorkspacePath: f.workspaceDir,
		Prompt: "other", Brief: "other",
	})
	testutil.FailErr(t, "enqueue other parent job", err)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', completed_at = ? WHERE id = ?`, now, otherJob)
	testutil.FailErr(t, "complete other parent job", err)

	// Seed this parent with an older unresolved overlay (ordinal 1) plus 25 settled historical rounds.
	w := f.createWorker(t, "bounded-w", "c-bounded", "implementer", "write", "")
	oldOverlayJob := f.enqueueAndAdmit(t, w, "job-old-overlay", api.WorkerStatusRunning, writeScope, "wt/old", nil)
	f.settleJob(t, w, 1, oldOverlayJob, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, "chk-old", true)

	for ord := int64(2); ord <= 26; ord++ {
		jid := "job-hist-" + string(rune('a'+ord-2))
		j := f.enqueueAndAdmit(t, w, jid, api.WorkerStatusRunning, readScope, "", nil)
		f.settleJob(t, w, ord, j, api.WorkerStatusComplete, "complete", api.WorkerMergeStatus(""), "", true)
	}

	reading, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               f.tasks,
		Facts:                workeroutcomes.WorkerFactsPort{Records: f.records},
	})
	testutil.FailErr(t, "ReadParent bounded", err)

	if len(reading.PendingDeliveryJobs) != 0 {
		t.Fatalf("unrelated parent pending outcome leaked into reading: %v", reading.PendingDeliveryJobs)
	}
	if !slices.Equal(reading.PendingOverlayJobs, []string{oldOverlayJob}) {
		t.Fatalf("older unresolved overlay = %v, want [%s]", reading.PendingOverlayJobs, oldOverlayJob)
	}
}

// A job the reading cannot load leaves the whole reading unknown, whichever
// read it was: absence and failure are different answers.
func TestEveryUnreadableJobLeavesTheParentReadingUnknown(t *testing.T) {
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	f := newLifecycleFixture(t)

	producer := f.createWorker(t, "producer", "c-prod", "implementer", "write", "")
	producerJob := f.enqueueAndAdmit(t, producer, "job-prod", api.WorkerStatusRunning, writeScope, "wt/prod", nil)
	dependent := f.createWorker(t, "dependent", "", "implementer", "write", "")
	f.enqueueAndAdmit(t, dependent, "job-dep", api.WorkerStatusPending, writeScope, "wt/dep", []string{producerJob})
	settled := f.createWorker(t, "settled", "c-set", "path-explorer", "read", "")
	f.enqueueAndAdmit(t, settled, "job-set", api.WorkerStatusRunning, readScope, "", nil)
	f.settleJob(t, settled, 1, "job-set", api.WorkerStatusComplete, "complete", "", "", true)

	read := func(ledger *failingLedger) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
			ProjectID:            f.projectID,
			CoordinatorSessionID: f.parentID,
			WorkerEnabled:        true,
			Ledger:               ledger,
			Facts:                workeroutcomes.WorkerFactsPort{Records: f.records, Decisions: f.decisions},
		})
	}
	whole := &failingLedger{CycleLedger: f.tasks}
	reading, err := read(whole)
	testutil.FailErr(t, "ReadParent", err)
	if !reading.Known || whole.reads == 0 {
		t.Fatalf("reading known=%v after %d job reads", reading.Known, whole.reads)
	}
	for n := 1; n <= whole.reads; n++ {
		reading, err := read(&failingLedger{CycleLedger: f.tasks, failRead: n})
		unknown, ok := workeroutcomes.IsReadUnknown(err)
		if !ok || unknown.Kind != workeroutcomes.ReadUnknownReadFailed || reading.Known || reading.WholeSetWait("").Satisfied {
			t.Errorf("job read %d of %d failed, reading = %+v, err = %v", n, whole.reads, reading, err)
		}
	}
}

func TestRosterUsesObservedLaterProducerRound(t *testing.T) {
	f := newLifecycleFixture(t)
	scope := api.TaskScope{Mode: api.TaskScopeModeRead}
	producer := f.createWorker(t, "producer", "c-prod", "path-explorer", "read", "")
	first := f.enqueueAndAdmit(t, producer, "first", api.WorkerStatusRunning, scope, "", nil)
	f.settleJob(t, producer, 1, first, api.WorkerStatusComplete, "partial", "", "", true)
	next := f.enqueueAndAdmit(t, producer, "next", api.WorkerStatusRunning, scope, "", nil)
	dependent := f.createWorker(t, "dependent", "", "path-explorer", "read", "")
	id := f.enqueueAndAdmit(t, dependent, "dependent", api.WorkerStatusPending, scope, "", []string{first})
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = created_at, legacy_folder_holders = 0 WHERE job_id = ?`, next)
	testutil.FailErr(t, "settle second round", err)
	reader := workerops.Reader{Jobs: f.tasks, Records: f.records}
	for _, tc := range []struct {
		raw   string
		state api.WorkerDependencyState
	}{
		{`{"status":42}`, api.WorkerDependencyStateUnreadable},
		{`{"status":"complete"}`, api.WorkerDependencyStateReady},
	} {
		_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json=? WHERE id=?`, tc.raw, next)
		testutil.FailErr(t, "update second round", err)
		task, found, err := f.tasks.ReadTask(t.Context(), id)
		if err != nil || !found || len(task.Dependencies) != 1 || task.Dependencies[0].State != tc.state {
			t.Fatalf("dependent = %+v, %v", task, err)
		}
		view, err := reader.Read(t.Context(), f.actor, dependent)
		testutil.FailErr(t, "read dependent roster entry", err)
		if latest := view.Facts.Latest; latest == nil || latest.Held != (tc.state != api.WorkerDependencyStateReady) {
			t.Fatalf("round for %s = %+v", tc.raw, latest)
		}
	}
}

func TestUnreadablePrerequisitePreventsIdle(t *testing.T) {
	for _, active := range []bool{false, true} {
		f := newLifecycleFixture(t)
		ctx := t.Context()
		job := api.WorkerTask{ProjectID: f.projectID, ParentSessionID: f.parentID, AgentType: "implementer", Prompt: "read", Brief: "read", ExecutionTarget: api.ExecutionTargetLocal}
		producer, err := f.queue.Enqueue(ctx, job)
		testutil.FailErr(t, "enqueue producer", err)
		job.AfterWorkers = []string{producer}
		consumer, err := f.queue.Enqueue(ctx, job)
		testutil.FailErr(t, "enqueue dependent", err)
		if active {
			job.AfterWorkers = nil
			_, err = f.queue.Enqueue(ctx, job)
			testutil.FailErr(t, "enqueue sibling", err)
		}
		_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status='complete',scope_json='[]',result_json='{"status":"complete"}' WHERE id=?`, producer)
		testutil.FailErr(t, "damage producer", err)
		_, err = f.db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) SELECT 'result', id, status, created_at FROM worker_jobs WHERE id=?`, producer)
		testutil.FailErr(t, "record result", err)
		testutil.FailErr(t, "acknowledge delivery", f.queue.MarkOutcomeDelivered(ctx, producer))
		reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
			ProjectID: f.projectID, CoordinatorSessionID: f.parentID, WorkerEnabled: true, Ledger: f.tasks,
			Facts: workeroutcomes.WorkerFactsPort{Records: f.records},
		})
		wait := reading.WholeSetWait("")
		if _, unknown := workeroutcomes.IsReadUnknown(err); !unknown || reading.Known || wait.Known || wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptUnknown {
			t.Errorf("active=%v reading error=%v wait=%+v", active, err, wait)
		}
		task, found, err := f.tasks.ReadTask(ctx, consumer)
		if err != nil || !found || len(task.Dependencies) != 1 || task.Dependencies[0].State != api.WorkerDependencyStateUnreadable {
			t.Fatalf("dependent=%+v err=%v", task, err)
		}
		_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json='{}' WHERE id=?`, producer)
		testutil.FailErr(t, "repair producer", err)
		if got := f.read(t).WholeSetWait(""); !got.Known || got.Satisfied || len(got.OutstandingWorkers) == 0 {
			t.Fatalf("after repair: %+v", got)
		}
	}
}

func TestDamagedQueuedWorkerCannotSustainWholeSetWait(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := t.Context()
	w := f.createWorker(t, "queued", "c-q", "path-explorer", "read", "")
	f.enqueueAndAdmit(t, w, "job-q", api.WorkerStatusPending, api.TaskScope{Mode: api.TaskScopeModeRead}, "", nil)
	_, err := f.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", w.ID)
	testutil.FailErr(t, "damage criteria", err)
	if job, err := f.queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "reader", ExecutionTarget: api.ExecutionTargetLocal}); job != nil || !errors.Is(err, jobstate.ErrUnreadableAssignment) {
		t.Fatalf("claim=%+v error=%v", job, err)
	}
	r := f.read(t)
	wait := r.WholeSetWait("")
	if wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptInstructions || r.Work().QueuedCount != 0 {
		t.Fatalf("unclaimable job: work=%+v wait=%+v", r.Work(), wait)
	}
}

func TestDamagedRoundRosterAndWait(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      api.WorkerStatus
		state       api.WorkerState
		op          workerstate.Operation
		interrupt   workeroutcomes.WaitInterruptReason
		open, slots int
	}{
		{"running", api.WorkerStatusRunning, api.WorkerStateWorking, workerstate.OpCancel, workeroutcomes.WaitInterruptNone, 1, 1},
		{"approval", api.WorkerStatusRunning, api.WorkerStateWorking, workerstate.OpCancel, workeroutcomes.WaitInterruptNone, 1, 1},
		{"parked", api.WorkerStatusWaiting, api.WorkerStateWorking, workerstate.OpCancel, workeroutcomes.WaitInterruptNone, 1, 0},
		{"asking", api.WorkerStatusHeld, api.WorkerStateAsking, workerstate.OpAnswer, workeroutcomes.WaitInterruptDecision, 1, 0},
		{"held", api.WorkerStatusHeld, api.WorkerStateRecovering, workerstate.OpWithdraw, workeroutcomes.WaitInterruptInstructions, 1, 0},
		{"queued", api.WorkerStatusPending, api.WorkerStateRecovering, workerstate.OpCancel, workeroutcomes.WaitInterruptInstructions, 1, 0},
		{"settled", api.WorkerStatusRunning, api.WorkerStateRecovering, workerstate.OpWithdraw, workeroutcomes.WaitInterruptNone, 0, 0},
		{"absent", "", api.WorkerStateRecovering, workerstate.OpWithdraw, workeroutcomes.WaitInterruptNone, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			ctx := t.Context()
			w := f.createWorker(t, "reader", "child", "path-explorer", "read", "")
			if tc.status != "" {
				f.enqueueAndAdmit(t, w, "job", tc.status, api.TaskScope{Mode: api.TaskScopeModeRead}, "", nil)
			}
			switch tc.name {
			case "settled":
				f.settleJob(t, w, 1, "job", api.WorkerStatusComplete, "complete", "", "", true)
			case "approval":
				f.approvals["child"] = true
			case "held":
				_, err := f.db.ExecContext(ctx, "UPDATE worker_jobs SET hold_reason='pause' WHERE id='job'")
				testutil.FailErr(t, "pause the run", err)
			case "asking":
				f.decisions.byChild["child"] = api.WorkerDecisionRequest{WorkerID: "job", Question: "Proceed?"}
			}
			_, err := f.db.ExecContext(ctx, "UPDATE workers SET files_json='[null]' WHERE id=?", w.ID)
			testutil.FailErr(t, "damage files", err)
			reader := workerops.Reader{Records: f.records, Jobs: f.tasks, Decisions: f.decisions, ApprovalWait: func(_ context.Context, id string) (bool, error) { return f.approvals[id], nil }}
			roster, err := (workerroster.Source{Reader: reader}).Build(ctx, f.parentID)
			testutil.FailErr(t, "roster", err)
			r := f.read(t)
			if len(roster.Rows) != 1 || len(r.Workers) != 1 {
				t.Fatalf("roster=%+v wait=%+v", roster, r)
			}
			row, wr := roster.Rows[0], r.Workers[0]
			if wr.State != tc.state || wr.Reason != workerstate.ReasonUnreadable || row.State != wr.State || row.Reason != wr.Reason || wr.Reusable || slices.Contains(wr.Ops, workerstate.OpInstruct) || !slices.Contains(wr.Ops, tc.op) || !slices.Contains(wr.Ops, workerstate.OpHistory) {
				t.Fatalf("roster=%+v worker=%+v", row, wr)
			}
			if tc.name == "asking" {
				id, unlock, err := (&workerops.Service{Reader: reader}).Asking(ctx, f.actor, w.Name)
				testutil.FailErr(t, "answer admission", err)
				unlock()
				if id != "job" {
					t.Fatalf("answer targets %q", id)
				}
			}
			work, wait := r.Work(), r.WholeSetWait("")
			if wait.InterruptReason != tc.interrupt || wait.Satisfied != (tc.open == 0) || work.OutstandingCount != tc.open || r.Capacity().OccupiedSlots != tc.slots || (tc.interrupt == workeroutcomes.WaitInterruptInstructions && (work.RunnableCount != 0 || len(wait.BlockedByInstructions) != 1 || !r.Obligations().HasActiveWork)) {
				t.Fatalf("work=%+v wait=%+v capacity=%+v", work, wait, r.Capacity())
			}
			if tc.name == "settled" && !r.Obligations().HasUnaccountedResults {
				t.Fatal("lost prior result")
			}
		})
	}
}

func TestStoppingDamagedRoundLeavesWaitForItsPeer(t *testing.T) {
	for _, name := range []string{"live", "reopened"} {
		t.Run(name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			ctx := t.Context()
			scope := api.TaskScope{Mode: api.TaskScopeModeRead}
			blocked := f.createWorker(t, "damaged", "child-b", "path-explorer", "read", "")
			peer := f.createWorker(t, "peer", "child-p", "path-explorer", "read", "")
			f.enqueueAndAdmit(t, blocked, "previous", api.WorkerStatusRunning, scope, "", nil)
			prior := f.settleJob(t, blocked, 1, "previous", api.WorkerStatusComplete, "complete", "", "", true)
			f.enqueueAndAdmit(t, blocked, "blocked", api.WorkerStatusPending, scope, "", nil)
			f.enqueueAndAdmit(t, peer, "active", api.WorkerStatusRunning, scope, "", nil)
			_, err := f.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", blocked.ID)
			testutil.FailErr(t, "damage", err)
			if name == "reopened" {
				f.records = workerrecords.New(f.db)
				services := worker.NewSQLServices(f.db, 8)
				f.queue, f.tasks = services.Queue, services.Tasks
			}
			r := f.read(t)
			wait := r.WholeSetWait("")
			if wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptInstructions || !slices.Equal(wait.InterruptHandles(), []string{blocked.Name}) || r.Work().OutstandingCount != 2 || r.Work().RunnableCount != 1 || r.Capacity().OccupiedSlots != 1 {
				t.Fatalf("mixed workers=%+v wait=%+v", r.Work(), wait)
			}
			svc := workerops.Service{Reader: workerops.Reader{Records: f.records, Jobs: f.tasks}}
			roster := workerroster.Source{Reader: svc.Reader, Shown: workerroster.NewShownQuestions()}
			checkRoster := func(beforeStop bool) {
				t.Helper()
				rows, omitted, err := roster.Template(ctx, f.parentID)
				testutil.FailErr(t, "live roster", err)
				if omitted != 0 || len(rows) != 2 {
					t.Fatalf("rows=%+v omitted=%d", rows, omitted)
				}
				row := rows[0]
				if row["name"] != blocked.Name || row["state"] != string(api.WorkerStateRecovering) || row["reason"] != strings.ReplaceAll(string(workerstate.ReasonUnreadable), "_", " ") {
					t.Fatalf("blocked worker not reported: %+v", rows)
				}
				if beforeStop && row["result_handle"] != prior {
					t.Fatalf("lost earlier result %s in %+v", prior, row)
				}
			}
			if selected := wait.SelectInterruptions([]string{peer.Name}); selected.InterruptReason != workeroutcomes.WaitInterruptNone || selected.Satisfied {
				t.Fatalf("unaffected peer's wait=%+v", selected)
			}
			checkRoster(true)
			var stopped workerops.Stop
			err = db.InTx(ctx, f.db, db.New(f.db), nil, func(_ *db.Queries, tx *sql.Tx) (err error) {
				stopped, err = svc.StopTx(ctx, tx, f.actor, workerrecords.Op{ID: "stop"}, blocked.ID, "")
				return err
			})
			testutil.FailErr(t, "record stop", err)
			testutil.FailErr(t, "stop round", f.queue.Cancel(ctx, stopped.JobID, nil))
			if stopped.JobID != "blocked" {
				t.Fatalf("stopped %+v", stopped)
			}
			testutil.FailErr(t, "deliver stop", f.queue.MarkOutcomeDelivered(ctx, "blocked"))
			checkRoster(false)
			wait = f.read(t).WholeSetWait("")
			if wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptNone || len(wait.OutstandingWorkers) != 1 || wait.OutstandingWorkers[0].WorkerID != peer.ID {
				t.Fatalf("after stop=%+v", wait)
			}
		})
	}
}

func TestWaitWorkerHandlesNameEachWorkerOnce(t *testing.T) {
	p := workeroutcomes.WholeSetProjection{InterruptReason: workeroutcomes.WaitInterruptInstructions, BlockedByInstructions: []workeroutcomes.WorkerRoundKey{{WorkerName: "reader", JobID: "job"}, {WorkerName: " reader "}, {JobID: "j"}, {WorkerID: "w"}, {}}}
	if got := p.InterruptHandles(); !slices.Equal(got, []string{"reader", "j", "w"}) {
		t.Fatalf("handles=%v", got)
	}
}
