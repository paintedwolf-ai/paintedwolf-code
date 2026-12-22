package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type assignmentHistoryRunner struct {
	fakePromptRunner
	messages []api.Message
	err      error
	childID  string
	jobID    string
}

func (r *assignmentHistoryRunner) GetWorkerJobMessages(ctx context.Context, childID, jobID string) ([]api.Message, error) {
	r.childID, r.jobID = childID, jobID
	if r.err != nil {
		return nil, r.err
	}
	reports, err := r.fakePromptRunner.GetWorkerJobMessages(ctx, childID, jobID)
	return append(append([]api.Message(nil), r.messages...), reports...), err
}

func TestExecuteRetryKeepsExistingAssignment(t *testing.T) {
	for _, attempt := range []int{1, 2} {
		runner := &assignmentHistoryRunner{messages: []api.Message{
			{ID: "assignment", Role: api.MessageRoleUser, WorkerID: "job-1", Content: "original rendered assignment", Kind: api.MessageKindWorkerAssignment},
			{ID: "tool-result", Role: api.MessageRoleTool, WorkerID: "job-1", Content: "done"},
		}}
		exec := newTestWorkerExecutor(t, runner)
		_, err := exec.Execute(t.Context(), api.WorkerTask{
			ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "assignment rendered differently on retry", Brief: "fixture",
			AgentType: "implementer", Attempt: attempt,
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute worker retry", err)
		if runner.childID != "child-1" || runner.jobID != "job-1" {
			t.Fatalf("assignment history scope = %q/%q", runner.childID, runner.jobID)
		}
		if len(runner.spawnCalls) != 0 || len(runner.promptCalls) != 1 || runner.promptCalls[0].text != "" {
			t.Fatalf("attempt %d replayed assignment: spawns=%v prompts=%+v", attempt, runner.spawnCalls, runner.promptCalls)
		}
	}
}

func TestExecuteAssignmentHistoryFailureStopsPrompt(t *testing.T) {
	failure := errors.New("transcript unavailable")
	runner := &assignmentHistoryRunner{err: failure}
	exec := newTestWorkerExecutor(t, runner)
	_, err := exec.Execute(t.Context(), api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
		Prompt: "assignment", Brief: "fixture", AgentType: "implementer",
	}, WorkerRunContext{ProjectDir: "/p"})
	if !errors.Is(err, failure) || len(runner.promptCalls) != 0 {
		t.Fatalf("history failure: err=%v prompts=%+v", err, runner.promptCalls)
	}
}

type settlementFixture struct {
	db      db.Handle
	q       *SQLQueue
	records *workerrecords.Store
	coord   workerrecords.Actor
	child   workerrecords.Actor
	worker  workerrecords.WorkerReceipt
	check   SettlementAdmissionCheck
}

func newSettlementFixture(t *testing.T, maxRunning int) *settlementFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-1", t.TempDir())
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`,
		testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	q := NewSQLServices(sqlDB, maxRunning).Queue
	records := workerrecords.New(sqlDB)
	f := &settlementFixture{
		db:      sqlDB,
		q:       q,
		records: records,
		coord:   workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		child:   workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"},
	}
	SetSettlementContinuation(q, records, func(ctx context.Context, req SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
		if f.check != nil {
			return f.check(ctx, req)
		}
		return "", nil
	})
	w, err := records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
		Charter: api.WorkerTaskCharter{Goal: "Ship the parser"},
	})
	testutil.FailErr(t, "create worker", err)
	f.worker = w
	return f
}

func (f *settlementFixture) seedAndClaim(t *testing.T, task api.WorkerTask, reviewSubject json.RawMessage) *api.WorkerTask {
	t.Helper()
	if task.ProjectID == "" {
		task.ProjectID = testdbseed.DefaultProjectID
	}
	if task.ParentSessionID == "" {
		task.ParentSessionID = "coord"
	}
	if task.ChildSessionID == "" {
		task.ChildSessionID = "child"
	}
	if task.AgentType == "" {
		task.AgentType = "implementer"
	}
	if task.Brief == "" {
		task.Brief = "Ship the parser"
	}
	if task.Prompt == "" {
		task.Prompt = "Implement part 1"
	}
	if task.ExecutionTarget == "" {
		task.ExecutionTarget = api.ExecutionTargetLocal
	}
	testutil.FailErr(t, "insert task", f.q.store.InsertTask(t.Context(), task))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + task.ID}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: task.ID, StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: string(task.ExecutionTarget), ReviewSubject: reviewSubject,
	})
	testutil.FailErr(t, "admit round", err)
	claimed, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: task.ProjectID, ClaimedBy: "test", ExecutionTarget: task.ExecutionTarget})
	testutil.FailErr(t, "claim task", err)
	if claimed.ID != task.ID {
		t.Fatalf("claimed %s, want %s", claimed.ID, task.ID)
	}
	return claimed
}

// Invariants I1, I2, I3, I19, I20, I32: atomic settlement of a delivered
// partial round admits the next round with copied authority, deterministic ID,
// no gap, no accounting, and runtime-release claim gating.
func TestSettlementAdmitsContinuationAtomically(t *testing.T) {
	f := newSettlementFixture(t, 4)
	reviewSubj := json.RawMessage(`{"result_id":"res-prev","worker_id":"w-prev","job_id":"job-prev","checkpoint_id":"cp-prev"}`)
	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:              "job-1",
		WorkspaceRootID: "root-1",
		WorkspacePath:   "/repo/root",
		DelegationID:    "del-1",
		LegID:           "leg-1",
		WorkflowRunID:   "run-1",
		WorkflowPhase:   "implement",
		WorkflowWorkID:  "work-1",
		Files:           []string{"pkg/a.go"},
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"pkg/a.go"}, BaseOverlayID: "base-ov-1"},
	}, reviewSubj)

	// Enqueue a dependent job waiting on job-1 (I3: must not release on partial).
	depTask := api.WorkerTask{
		ID: "job-dep", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		AgentType: "repo-researcher", Prompt: "verify", Brief: "verify", ExecutionTarget: api.ExecutionTargetLocal,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AfterWorkers: []string{"job-1"},
	}
	testutil.FailErr(t, "insert dependent", f.q.store.InsertTask(t.Context(), depTask))

	res := api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusPartial),
		Provenance: api.WorkerResultProvenanceCompleteLeg,
		Summary:    "part 1 done",
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "partial",
			Brief:     "part 1 done",
		},
	}
	comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, res, claimed.ClaimToken, api.WorkerMergeStatusPending, false, "", "cp-1", "")
	testutil.FailErr(t, "complete job-1", err)
	wantNextID := NextRoundJobID("job-1")
	if !comp.Committed || comp.Suspended || comp.NextJobID != wantNextID || comp.NextRound != 2 || comp.NextRefused != "" {
		t.Fatalf("completion = %+v, want next=%s round=2", comp, wantNextID)
	}

	// Verify rounds state: round 1 records next_round=2, round 2 has started_by=continuation.
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "list rounds", err)
	if len(rounds) != 2 {
		t.Fatalf("rounds len = %d, want 2", len(rounds))
	}
	if rounds[0].NextRound != 2 || rounds[0].NextRefused != "" || rounds[0].StartedBy != api.WorkerRoundStartedByDispatch {
		t.Fatalf("round 1 = %+v", rounds[0])
	}
	if rounds[1].Ordinal != 2 || rounds[1].JobID != wantNextID || rounds[1].StartedBy != api.WorkerRoundStartedByContinuation || rounds[1].SettledAt != "" {
		t.Fatalf("round 2 = %+v", rounds[1])
	}
	if rounds[1].ReviewSubject != string(reviewSubj) {
		t.Fatalf("round 2 review subject = %q, want %q", rounds[1].ReviewSubject, string(reviewSubj))
	}

	// I20: settlement never accounts for round 1's result.
	disps, err := f.records.Dispositions(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "dispositions", err)
	if len(disps) != 0 {
		t.Fatalf("settlement unexpectedly wrote dispositions: %+v", disps)
	}

	// I19: next job copied authority, scope, base_overlay_id, workflow binding.
	nextTask, ok := f.q.Get(wantNextID)
	if !ok || nextTask == nil {
		t.Fatalf("next task %s missing", wantNextID)
	}
	if nextTask.Status != api.WorkerStatusPending || nextTask.SpawnReason != "" || nextTask.Prompt != "" {
		t.Fatalf("next task status=%s spawn=%q prompt=%q", nextTask.Status, nextTask.SpawnReason, nextTask.Prompt)
	}
	if nextTask.Scope == nil || nextTask.Scope.Mode != api.TaskScopeModeWrite || nextTask.Scope.BaseOverlayID != "base-ov-1" || len(nextTask.Scope.Paths) != 1 || nextTask.Scope.Paths[0] != "pkg/a.go" {
		t.Fatalf("next task scope = %+v", nextTask.Scope)
	}
	if nextTask.WorkspaceRootID != "root-1" || nextTask.WorkspacePath != "/repo/root" ||
		nextTask.WorkflowRunID != "run-1" || nextTask.WorkflowPhase != "implement" || nextTask.WorkflowWorkID != "work-1" ||
		nextTask.DelegationID != "del-1" || nextTask.LegID != "leg-1" || nextTask.AgentType != "implementer" {
		t.Fatalf("next task authority mismatch: %+v", nextTask)
	}

	// I3 & I32: before MarkOutcomeDelivered(job-1), neither round 2 nor dependent is claimable.
	_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	if !errors.Is(err, ErrNoPendingJobs) {
		t.Fatalf("claim before runtime release = %v, want ErrNoPendingJobs", err)
	}

	// RoundFrame for round 2 carries StartedBy=continuation and DeliveredResult=round1.ResultID.
	frame, hasFrame, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "round frame", err)
	if !hasFrame || frame.Ordinal != 2 || frame.StartedBy != api.WorkerRoundStartedByContinuation || frame.DeliveredResult != rounds[0].ResultID || frame.PriorLegStatus != "" {
		t.Fatalf("round 2 frame = %+v has=%v", frame, hasFrame)
	}

	// I32: once round 1's outcome is marked delivered (runtime released), round 2 becomes claimable.
	testutil.FailErr(t, "mark delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))
	claimed2, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 2", err)
	if claimed2.ID != wantNextID {
		t.Fatalf("claimed2 = %s, want %s", claimed2.ID, wantNextID)
	}
}

// Invariant I18: only an accepted complete_leg report continues; cancellation
// and non-report provenances never start a next round. Also verifies RoundFrame
// carries PriorLegStatus == "blocked" for a round following blocked.
func TestSettlementProvenanceAndBlockedFrame(t *testing.T) {
	cases := []struct {
		name       string
		provenance api.WorkerResultProvenance
		legStatus  string
		status     string
	}{
		{"empty_provenance", "", "partial", string(api.WorkerSummaryStatusPartial)},
		{"cancel_complete_leg", api.WorkerResultProvenanceCancelCompleteLeg, "partial", string(api.WorkerSummaryStatusPartial)},
		{"stopped", api.WorkerResultProvenanceStopped, "partial", string(api.WorkerSummaryStatusFailed)},
		{"report_missing", api.WorkerResultProvenanceReportMissing, "partial", string(api.WorkerSummaryStatusFailed)},
		{"spend_limit", api.WorkerResultProvenanceSpendLimit, "partial", string(api.WorkerSummaryStatusFailed)},
		{"complete_leg_complete", api.WorkerResultProvenanceCompleteLeg, "complete", string(api.WorkerSummaryStatusComplete)},
		{"complete_leg_blocked", api.WorkerResultProvenanceCompleteLeg, "blocked", string(api.WorkerSummaryStatusPartial)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			claimed := f.seedAndClaim(t, api.WorkerTask{
				ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			}, nil)
			comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
				Status:           tc.status,
				Provenance:       tc.provenance,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: tc.legStatus},
			}, claimed.ClaimToken, "", false, "", "", "")
			testutil.FailErr(t, "complete", err)
			if !comp.Committed || comp.NextJobID != "" || comp.NextRound != 0 || comp.NextRefused != "" {
				t.Fatalf("completion = %+v, want no next round", comp)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds", err)
			if len(rounds) != 1 || rounds[0].NextRound != 0 || rounds[0].NextRefused != "" {
				t.Fatalf("rounds = %+v", rounds)
			}
			if tc.legStatus == "blocked" {
				// Starting a follow-up round after blocked must surface PriorLegStatus="blocked".
				testutil.FailErr(t, "insert job-2", f.q.store.InsertTask(t.Context(), api.WorkerTask{
					ID: "job-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
					AgentType: "implementer", Prompt: "unblock", Brief: "Ship the parser", ExecutionTarget: api.ExecutionTargetLocal,
				}))
				_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-2"}, f.worker.WorkerID, workerrecords.RoundSpec{
					JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "use fallback",
				})
				testutil.FailErr(t, "admit round 2", err)
				frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
				testutil.FailErr(t, "frame after blocked", err)
				if !ok || frame.PriorLegStatus != "blocked" || frame.StartedBy != api.WorkerRoundStartedByInstruction || frame.DeliveredResult != "" {
					t.Fatalf("frame after blocked = %+v ok=%v", frame, ok)
				}
			}
		})
	}
}

// Invariants I2 & I19: typed refusals commit without admitting a next round;
// unsealed results record result_unsealed; storage errors roll back the whole
// settlement; claim-time re-check refuses withdrawn approval; busy slots queue
// without refusal.
func TestSettlementRefusalsRollbackAndClaimRecheck(t *testing.T) {
	for _, ref := range []api.WorkerRoundNextRefused{
		api.WorkerRoundNextRefusedSpendLimit,
		api.WorkerRoundNextRefusedWorkflowStopped,
		api.WorkerRoundNextRefusedApprovalWithdrawn,
		api.WorkerRoundNextRefusedWriteOverlap,
	} {
		t.Run("refusal_"+string(ref), func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
				return ref, nil
			}
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
			comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusPartial),
				Provenance:       api.WorkerResultProvenanceCompleteLeg,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
			}, claimed.ClaimToken, "", false, "", "", "")
			testutil.FailErr(t, "complete with refusal", err)
			if !comp.Committed || comp.NextJobID != "" || comp.NextRefused != ref {
				t.Fatalf("completion = %+v, want refused=%s", comp, ref)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds", err)
			if len(rounds) != 1 || rounds[0].NextRound != 0 || rounds[0].NextRefused != ref {
				t.Fatalf("rounds = %+v", rounds)
			}
		})
	}

	t.Run("unsealed_write_result", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			Provenance:       api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}, claimed.ClaimToken, api.WorkerMergeStatusPending, false, "", "", "")
		testutil.FailErr(t, "complete unsealed", err)
		if !comp.Committed || comp.NextJobID != "" || comp.NextRefused != api.WorkerRoundNextRefusedResultUnsealed {
			t.Fatalf("completion = %+v, want result_unsealed", comp)
		}
	})

	t.Run("storage_error_rolls_back", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		storageErr := errors.New("sqlite busy")
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return "", storageErr
		}
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			Provenance:       api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}, claimed.ClaimToken, "", false, "", "", "")
		if !errors.Is(err, storageErr) || comp.Committed {
			t.Fatalf("storage error: comp=%+v err=%v", comp, err)
		}
		job, ok := f.q.Get("job-1")
		if !ok || job.Status != api.WorkerStatusRunning {
			t.Fatalf("job-1 after rollback = %+v, want running", job)
		}
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after rollback", err)
		if len(rounds) != 1 || rounds[0].SettledAt != "" {
			t.Fatalf("rounds after rollback = %+v", rounds)
		}
	})

	t.Run("claim_time_recheck_refuses_withdrawn_approval", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			Provenance:       api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		testutil.FailErr(t, "mark delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

		// Withdraw approval between admission and claim.
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return api.WorkerRoundNextRefusedApprovalWithdrawn, nil
		}
		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if !errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("claim with withdrawn approval = %v, want ErrNoPendingJobs", err)
		}
		nextJob, ok := f.q.Get(comp.NextJobID)
		if !ok || nextJob.Status != api.WorkerStatusFailed {
			t.Fatalf("refused next job = %+v, want failed", nextJob)
		}
		if nextJob.Failure == nil || nextJob.Failure.NextRefused != api.WorkerRoundNextRefusedApprovalWithdrawn {
			t.Fatalf("refused next job failure = %+v, want next_refused=approval_withdrawn", nextJob.Failure)
		}
		if strings.Contains(nextJob.Error, "continuation round refused at claim") {
			t.Fatalf("refused next job error leaked Go sentence: %q", nextJob.Error)
		}
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after claim refusal", err)
		if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" {
			t.Fatalf("earlier round lost next_round: %+v", rounds)
		}
	})

	t.Run("busy_slots_queues_without_refusal", func(t *testing.T) {
		f := newSettlementFixture(t, 1)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		// Occupy the sole slot with another running job after job-1 settles.
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			Provenance:       api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		if !comp.Committed || comp.NextRound != 2 || comp.NextRefused != "" {
			t.Fatalf("busy slots completion = %+v, want admitted round 2 without refusal", comp)
		}
		testutil.FailErr(t, "insert other", f.q.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-other", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
			AgentType: "repo-researcher", Prompt: "other", Brief: "other", ExecutionTarget: api.ExecutionTargetLocal,
		}))
		other, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim other", err)
		if other.ID != "job-other" {
			t.Fatalf("claimed %s, want job-other", other.ID)
		}
		testutil.FailErr(t, "mark delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))
		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if !errors.Is(err, ErrMaxWorkers) {
			t.Fatalf("claim while slot busy = %v, want ErrMaxWorkers", err)
		}
	})
}

type continuationTrackingRunner struct {
	assignmentHistoryRunner
	continuationCalls []string
	workerCalls       []string
}

func (r *continuationTrackingRunner) PromptWorker(ctx context.Context, sessionID, jobID, text string) (*promptresult.Result, error) {
	r.workerCalls = append(r.workerCalls, text)
	return r.assignmentHistoryRunner.PromptWorker(ctx, sessionID, jobID, text)
}

func (r *continuationTrackingRunner) PromptWorkerContinuation(ctx context.Context, sessionID, jobID, text string) (*promptresult.Result, error) {
	r.continuationCalls = append(r.continuationCalls, text)
	return r.Prompt(ctx, sessionID, text)
}

type stubSettlementRounds map[string]api.WorkerRoundStartedBy

func (m stubSettlementRounds) SettlementRoundStartedBy(_ context.Context, jobID string) (api.WorkerRoundStartedBy, bool, error) {
	sb, ok := m[jobID]
	return sb, ok, nil
}

func TestContinuationEntryStoredOnceAcrossRetries(t *testing.T) {
	t.Run("first_attempt_submits_host_continuation_entry", func(t *testing.T) {
		runner := &continuationTrackingRunner{}
		exec := newTestWorkerExecutor(t, runner)
		exec.SettlementRounds = stubSettlementRounds{"job-2": api.WorkerRoundStartedByContinuation}
		_, err := exec.Execute(t.Context(), api.WorkerTask{
			ID: "job-2", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "", Brief: "Ship the parser",
			AgentType: "implementer",
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute continuation", err)
		if len(runner.workerCalls) != 0 {
			t.Fatalf("continuation called PromptWorker: %v", runner.workerCalls)
		}
		if len(runner.continuationCalls) != 1 || runner.continuationCalls[0] == "" {
			t.Fatalf("continuation calls = %v", runner.continuationCalls)
		}
	})

	t.Run("started_by_distinguishes_continuation_and_instruction_entries", func(t *testing.T) {
		contRunner := &continuationTrackingRunner{}
		contExec := newTestWorkerExecutor(t, contRunner)
		contExec.SettlementRounds = stubSettlementRounds{"job-cont": api.WorkerRoundStartedByContinuation}
		_, err := contExec.Execute(t.Context(), api.WorkerTask{
			ID: "job-cont", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "", Brief: "Ship the parser",
			AgentType: "implementer",
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute continuation round", err)

		instRunner := &continuationTrackingRunner{}
		instExec := newTestWorkerExecutor(t, instRunner)
		instExec.SettlementRounds = stubSettlementRounds{"job-inst": api.WorkerRoundStartedByInstruction}
		_, err = instExec.Execute(t.Context(), api.WorkerTask{
			ID: "job-inst", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "", Brief: "Ship the parser",
			AgentType: "implementer",
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute instruction-started settlement round", err)

		if len(contRunner.continuationCalls) != 1 || len(instRunner.continuationCalls) != 1 {
			t.Fatalf("calls cont=%v inst=%v", contRunner.continuationCalls, instRunner.continuationCalls)
		}
		if contRunner.continuationCalls[0] == "" || instRunner.continuationCalls[0] == "" {
			t.Fatalf("empty entry cont=%q inst=%q", contRunner.continuationCalls[0], instRunner.continuationCalls[0])
		}
		if contRunner.continuationCalls[0] == instRunner.continuationCalls[0] {
			t.Fatalf("continuation and instruction settlement rounds rendered identical entry %q", contRunner.continuationCalls[0])
		}

		if _, err := RenderWorkerContinuationEntry(t.Context(), contExec.Injects, prompts.Reader{}, "parent-1", api.WorkerRoundStartedByDispatch); err == nil {
			t.Fatal("RenderWorkerContinuationEntry accepted dispatch started_by")
		}
		if _, err := RenderWorkerContinuationEntry(t.Context(), contExec.Injects, prompts.Reader{}, "parent-1", ""); err == nil {
			t.Fatal("RenderWorkerContinuationEntry accepted empty started_by")
		}
	})

	t.Run("retry_reuses_persisted_continuation_entry", func(t *testing.T) {
		runner := &continuationTrackingRunner{}
		runner.messages = []api.Message{
			{ID: "cont-1", Role: api.MessageRoleUser, WorkerID: "job-2", Content: "stored entry", Kind: api.MessageKindWorkerContinuation},
		}
		exec := newTestWorkerExecutor(t, runner)
		exec.SettlementRounds = stubSettlementRounds{"job-2": api.WorkerRoundStartedByContinuation}
		_, err := exec.Execute(t.Context(), api.WorkerTask{
			ID: "job-2", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "", Brief: "Ship the parser",
			AgentType: "implementer", Attempt: 2,
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute continuation retry", err)
		if len(runner.continuationCalls) != 1 || runner.continuationCalls[0] != "" {
			t.Fatalf("retry replayed continuation entry: %v", runner.continuationCalls)
		}
	})
}

func (f *settlementFixture) claimNext(t *testing.T, wantJobID string) string {
	t.Helper()
	claimed, err := f.q.ClaimNext(t.Context(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim "+wantJobID, err)
	if claimed == nil || claimed.ID != wantJobID {
		t.Fatalf("claimed = %+v, want %s", claimed, wantJobID)
	}
	return claimed.ClaimToken
}

func deliveredResult(legStatus string) api.WorkerResult {
	return api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: legStatus, Brief: "done"},
	}
}

type settlementInstructionCase struct {
	name            string
	resultStatus    string
	provenance      api.WorkerResultProvenance
	legStatus       string
	sendInstruction bool
	instructionBody string
	blockIt         bool
	cancelRequested bool
	refusal         api.WorkerRoundNextRefused
	wantNextRound   int64
	wantStartedBy   api.WorkerRoundStartedBy
	wantNextRefused api.WorkerRoundNextRefused
	wantPriorLeg    string
	wantOutstanding bool
}

// Invariants I1 (full table at CompleteJob), I5 (stop/cancel wins over
// outstanding instructions), I7 (settled round with an outstanding instruction
// either admits a next round holding it or leaves the worker stopped with it
// still outstanding), and I15 (unshowable instructions start nothing).
func TestSettlementWithOutstandingInstructionsTable(t *testing.T) {
	cases := []settlementInstructionCase{
		{
			name:            "complete with outstanding admits instruction round",
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   api.WorkerRoundStartedByInstruction,
		},
		{
			name:            "complete with none stops",
			legStatus:       "complete",
			sendInstruction: false,
			wantNextRound:   0,
		},
		{
			name:            "blocked with outstanding admits instruction round carrying prior_leg_status",
			legStatus:       "blocked",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   api.WorkerRoundStartedByInstruction,
			wantPriorLeg:    "blocked",
		},
		{
			name:            "blocked with none stops",
			legStatus:       "blocked",
			sendInstruction: false,
			wantNextRound:   0,
		},
		{
			name:            "partial with outstanding admits continuation round opening with instruction",
			legStatus:       "partial",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   api.WorkerRoundStartedByContinuation,
		},
		{
			name:            "failed round with outstanding starts nothing and keeps it outstanding",
			resultStatus:    string(api.WorkerSummaryStatusFailed),
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "non-report provenance with outstanding starts nothing and keeps it outstanding",
			provenance:      api.WorkerResultProvenanceSpendLimit,
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "host refusal comes before outstanding instruction",
			legStatus:       "complete",
			sendInstruction: true,
			refusal:         api.WorkerRoundNextRefusedSpendLimit,
			wantNextRound:   0,
			wantNextRefused: api.WorkerRoundNextRefusedSpendLimit,
			wantOutstanding: true,
		},
		{
			name:            "cancel requested wins over outstanding instruction (I5)",
			legStatus:       "complete",
			sendInstruction: true,
			cancelRequested: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "blocked message is not outstanding and starts nothing (I15)",
			legStatus:       "complete",
			sendInstruction: true,
			blockIt:         true,
			wantNextRound:   0,
		},
		{
			name:            "max-size instruction fits opening and starts round (I15)",
			legStatus:       "complete",
			sendInstruction: true,
			instructionBody: strings.Repeat("x", workerrecords.MaxMessageBodyBytes-workerrecords.FramedMessageBytes(workerrecords.Message{Seq: 1}, "")),
			wantNextRound:   2,
			wantStartedBy:   api.WorkerRoundStartedByInstruction,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSettlementInstructionCase(t, tc)
		})
	}
}

func runSettlementInstructionCase(t *testing.T, tc settlementInstructionCase) {
	t.Helper()
	f := newSettlementFixture(t, 4)
	if tc.refusal != "" {
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return tc.refusal, nil
		}
	}
	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)

	var sentSeq int64
	if tc.sendInstruction {
		body := tc.instructionBody
		if body == "" {
			body = "follow-up check"
		}
		m, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-1"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: body,
		})
		testutil.FailErr(t, "append instruction", err)
		sentSeq = m.Seq
		if tc.blockIt {
			testutil.FailErr(t, "block instruction", f.records.RecordBlock(t.Context(), f.child, f.worker.WorkerID, sentSeq, workerrecords.BlockReasonScreened))
		}
	}
	if tc.cancelRequested {
		now := timelayout.Format(time.Now().UTC())
		_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET cancel_requested_at = ? WHERE id = 'job-1'`, now)
		testutil.FailErr(t, "mark cancel requested", err)
	}

	res := deliveredResult(tc.legStatus)
	if tc.resultStatus != "" {
		res.Status = tc.resultStatus
	}
	if tc.provenance != "" {
		res.Provenance = tc.provenance
	}
	comp, err := f.q.store.CompleteJob(t.Context(), "job-1", res, claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete job-1", err)
	if tc.cancelRequested {
		if comp.Committed {
			t.Fatal("I5 violated: CompleteJob committed after cancel was requested")
		}
		testutil.FailErr(t, "finish canceled job-1", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
			Status: string(api.WorkerStatusCanceled),
		}))
	} else if !comp.Committed {
		t.Fatal("completion did not commit")
	}
	if comp.NextRound != tc.wantNextRound || comp.NextRefused != tc.wantNextRefused {
		t.Fatalf("completion = %+v, want NextRound=%d NextRefused=%q", comp, tc.wantNextRound, tc.wantNextRefused)
	}

	if tc.wantNextRound > 0 {
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 2 || rounds[1].StartedBy != tc.wantStartedBy {
			t.Fatalf("rounds = %+v, want round 2 started_by=%q", rounds, tc.wantStartedBy)
		}
		sb, admitted, err := f.records.SettlementRoundStartedBy(t.Context(), comp.NextJobID)
		testutil.FailErr(t, "settlement round started_by", err)
		if !admitted || sb != tc.wantStartedBy {
			t.Fatalf("SettlementRoundStartedBy(%s) = (%q, %v), want (%q, true)", comp.NextJobID, sb, admitted, tc.wantStartedBy)
		}
		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "round 2 frame", err)
		if !ok || frame.Ordinal != 2 || frame.PriorLegStatus != tc.wantPriorLeg {
			t.Fatalf("frame = %+v (ok=%v), want ordinal=2 prior_leg=%q", frame, ok, tc.wantPriorLeg)
		}
		if tc.sendInstruction && (len(frame.Instructions) != 1 || frame.Instructions[0].Seq != sentSeq) {
			t.Fatalf("round 2 opening instructions = %+v, want seq %d", frame.Instructions, sentSeq)
		}
	} else if tc.wantOutstanding {
		// I7: worker stopped with instruction still outstanding.
		out, err := f.records.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes,
		})
		testutil.FailErr(t, "outstanding after stop", err)
		if len(out.Messages) != 1 || out.Messages[0].Seq != sentSeq {
			t.Fatalf("I7 violated: stopped worker outstanding = %+v, want seq %d", out.Messages, sentSeq)
		}
	}
}

// Invariant I15 (end-to-end settlement drain): an overflow backlog larger than
// MaxFrameInstructionBytes drains automatically across CompleteJob settlements
// in at most N rounds, and stops cleanly once every instruction has been shown.
func TestSettlementDrainsOverflowBacklogInBoundedRounds(t *testing.T) {
	f := newSettlementFixture(t, 4)
	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)

	// Queue 7 instructions of 5000 bytes each (3 fit per 16 KiB opening bound).
	const total = 7
	for i := range total {
		_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("ov-%d", i)}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: strings.Repeat(fmt.Sprintf("%d", i), 5000),
		})
		testutil.FailErr(t, "append overflow", err)
	}

	// Round 1 delivers complete without showing them -> opens round 2.
	comp, err := f.q.store.CompleteJob(t.Context(), "job-1", deliveredResult("complete"), claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 1", err)
	if comp.NextRound != 2 || comp.NextJobID == "" {
		t.Fatalf("round 1 comp = %+v, want next round 2", comp)
	}
	testutil.FailErr(t, "mark round 1 delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

	seen := map[int64]bool{}
	roundsRun := 0
	for comp.NextJobID != "" {
		roundsRun++
		if roundsRun > total {
			t.Fatalf("I15 violated: backlog of %d did not drain within %d rounds", total, total)
		}
		jobID := comp.NextJobID
		tok := f.claimNext(t, jobID)
		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "frame "+jobID, err)
		if !ok || len(frame.Instructions) == 0 {
			t.Fatalf("round %d opened with no instructions", roundsRun+1)
		}
		refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
		for _, inst := range frame.Instructions {
			if seen[inst.Seq] {
				t.Fatalf("instruction seq %d repeated in opening", inst.Seq)
			}
			seen[inst.Seq] = true
			refs = append(refs, workerrecords.MessageRef{WorkerID: f.worker.WorkerID, Seq: inst.Seq})
		}
		_, err = f.records.RecordReads(t.Context(), f.child, refs, workerrecords.ReadSourcePresented, "resp-"+jobID)
		testutil.FailErr(t, "record reads "+jobID, err)

		comp, err = f.q.store.CompleteJob(t.Context(), jobID, deliveredResult("complete"), tok, "", false, "", "", "")
		testutil.FailErr(t, "complete "+jobID, err)
		testutil.FailErr(t, "mark delivered "+jobID, f.q.MarkOutcomeDelivered(t.Context(), jobID))
	}
	if len(seen) != total {
		t.Fatalf("shown %d instructions, want %d", len(seen), total)
	}
	if roundsRun != 3 {
		t.Fatalf("drained 7 x 5000B instructions in %d rounds, want 3 (3+3+1)", roundsRun)
	}
}

func partialDeliveredResult(summary string) api.WorkerResult {
	return api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusPartial),
		Provenance: api.WorkerResultProvenanceCompleteLeg,
		Summary:    summary,
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "partial",
			Brief:     summary,
		},
	}
}

func markJobDelivered(t *testing.T, f *settlementFixture, jobID string) {
	t.Helper()
	testutil.FailErr(t, "mark outcome delivered", f.q.MarkOutcomeDelivered(t.Context(), jobID))
}

func newOpsForFixture(f *settlementFixture) *workerops.Service {
	return &workerops.Service{
		Reader:  workerops.Reader{Records: f.records, Jobs: f.q},
		Release: f.q.ReleaseAdmitted,
	}
}

// Invariant I4: No part is refused for what it holds. A partial delivery from
// a round that changed no file and made no tool call besides delivery is
// accepted for both write and read workers, and its result records nothing changed.
func TestEmptyPartialDeliveryAcceptedAndRecordsNoChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
		scopeMode api.TaskScopeMode
	}{
		{name: "write_worker", agentType: "implementer", scopeMode: api.TaskScopeModeWrite},
		{name: "read_worker", agentType: "repo-researcher", scopeMode: api.TaskScopeModeRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eval, err := workercompletion.EvaluateWorkerSummary(t.Context(), workercompletion.WorkerSummaryEvalInput{
				AgentType: tc.agentType,
				Report: workercompletion.WorkerCompletionReport{
					LegStatus: "partial",
					Brief:     "Design analysis complete; implementation follows.",
				},
				ChildSessionID: "child",
			})
			testutil.FailErr(t, "evaluate empty partial summary", err)
			if eval.Status != string(api.WorkerSummaryStatusComplete) || eval.Report.LegStatus != "partial" || eval.HintCode != "" {
				t.Fatalf("empty partial eval = (status=%q, leg=%q, hint=%q), want complete/partial with no hint", eval.Status, eval.Report.LegStatus, eval.HintCode)
			}

			f := newSettlementFixture(t, 4)
			claimed := f.seedAndClaim(t, api.WorkerTask{
				ID:        "job-empty-" + tc.name,
				AgentType: tc.agentType,
				Scope:     &api.TaskScope{Mode: tc.scopeMode},
			}, nil)
			committed, err := f.q.Complete(t.Context(), claimed, partialDeliveredResult("Design note ready"))
			testutil.FailErr(t, "complete empty partial", err)
			if !committed {
				t.Fatalf("expected completion to commit")
			}
			got, ok := f.q.Get(claimed.ID)
			if !ok || got.Result == nil {
				t.Fatalf("expected stored result, got %+v", got)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" {
				t.Fatalf("expected continuation admitted after empty partial, got %+v", rounds)
			}
		})
	}
}

type faultingOutbox struct {
	failJobID string
}

func (o *faultingOutbox) EnqueueTx(_ context.Context, _ *sql.Tx, _ api.EventTopic, key events.PublishKey, _ any) error {
	if o.failJobID != "" && key.Facet == o.failJobID {
		return fmt.Errorf("injected outbox failure for %s", key.Facet)
	}
	return nil
}

func (*faultingOutbox) Notify() {}

// Invariant I2: injecting a failure at every write inside CompleteJob leaves
// one of the four allowed outcomes (here, cleanly rolled back with no partial
// next round), and settling again after the fault clears produces exactly one
// next round.
func TestSettlementWriteFaultInjectionAndRetry(t *testing.T) {
	wantNextID := NextRoundJobID("job-1")
	faults := []struct {
		name          string
		trigger       string
		failOutboxJob string
	}{
		{
			name: "complete_worker_job",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF status ON worker_jobs
				WHEN NEW.id = 'job-1' AND NEW.status = 'complete'
				BEGIN SELECT RAISE(ABORT, 'injected complete_worker_job'); END`,
		},
		{
			name: "complete_worker_attempt",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF status ON worker_attempts
				WHEN NEW.worker_job_id = 'job-1' AND NEW.status = 'succeeded'
				BEGIN SELECT RAISE(ABORT, 'injected complete_worker_attempt'); END`,
		},
		{
			name: "insert_worker_result",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_results
				WHEN NEW.worker_job_id = 'job-1'
				BEGIN SELECT RAISE(ABORT, 'injected insert_worker_result'); END`,
		},
		{
			name: "settle_worker_round",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF settled_at ON worker_rounds
				WHEN NEW.job_id = 'job-1' AND NEW.settled_at IS NOT NULL
				BEGIN SELECT RAISE(ABORT, 'injected settle_worker_round'); END`,
		},
		{
			name: "insert_next_job",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_jobs
				WHEN NEW.id != 'job-1'
				BEGIN SELECT RAISE(ABORT, 'injected insert_next_job'); END`,
		},
		{
			name: "allocate_worker_round_ordinal",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF next_round_ordinal ON workers
				BEGIN SELECT RAISE(ABORT, 'injected allocate_worker_round_ordinal'); END`,
		},
		{
			name: "admit_next_round",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_rounds
				WHEN NEW.ordinal = 2
				BEGIN SELECT RAISE(ABORT, 'injected admit_next_round'); END`,
		},
		{
			name:          "outbox_next_job",
			failOutboxJob: wantNextID,
		},
		{
			name:          "outbox_settled_job",
			failOutboxJob: "job-1",
		},
	}

	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}

	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			outbox := &faultingOutbox{}
			f.q.SetEventOutbox(outbox)
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
			if tc.trigger != "" {
				_, err := f.db.ExecContext(t.Context(), tc.trigger)
				testutil.FailErr(t, "install trigger", err)
			}
			outbox.failJobID = tc.failOutboxJob

			comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
			if err == nil || comp.Committed {
				t.Fatalf("fault %s: comp=%+v err=%v, want rollback error", tc.name, comp, err)
			}

			// Verify one of the four allowed outcomes: fully rolled back to running/unsettled.
			job1, ok := f.q.Get("job-1")
			if !ok || job1.Status != api.WorkerStatusRunning {
				t.Fatalf("after fault %s: job-1 = %+v, want running", tc.name, job1)
			}
			if nextJob, exists := f.q.Get(wantNextID); exists || nextJob != nil {
				t.Fatalf("after fault %s: partial next job persisted: %+v", tc.name, nextJob)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds after fault", err)
			if len(rounds) != 1 || rounds[0].SettledAt != "" || rounds[0].NextRound != 0 || rounds[0].NextRefused != "" {
				t.Fatalf("after fault %s: rounds = %+v", tc.name, rounds)
			}

			// Clear fault, settle again, and assert exactly one next round.
			if tc.trigger != "" {
				_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_step`)
				testutil.FailErr(t, "drop trigger", err)
			}
			outbox.failJobID = ""

			comp, err = f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
			testutil.FailErr(t, "retry settle after fault", err)
			if !comp.Committed || comp.NextJobID != wantNextID || comp.NextRound != 2 || comp.NextRefused != "" {
				t.Fatalf("retry settle = %+v, want next=%s round=2", comp, wantNextID)
			}
			rounds, err = f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds after retry", err)
			if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[1].Ordinal != 2 || rounds[1].JobID != wantNextID {
				t.Fatalf("rounds after retry = %+v, want exactly 2 rounds", rounds)
			}
		})
	}
}

// Invariants I5 and I36: A stop is ordered on the worker's row. Whichever of
// stop and settlement commits first, no pending or running job remains until a
// new coordinator instruction; a cancel of a finished earlier job reports it
// finished and leaves the worker untouched.
func TestStopOrderedOnWorkerRowAndNamedEarlierJob(t *testing.T) {
	t.Run("stop_before_settlement_admits_nothing", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-stop-first",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		unsettledJobID, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		if unsettledJobID != claimed.ID {
			t.Fatalf("unsettledJobID = %q, want %q", unsettledJobID, claimed.ID)
		}
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete after stop recorded", err)
		if !comp.Committed {
			t.Fatalf("expected completion to commit when only worker stop_requested_at was set")
		}
		if comp.NextJobID != "" || comp.NextRound != 0 || comp.NextRefused != "" {
			t.Fatalf("expected no next round after stop, got %+v", comp)
		}
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 1 {
			t.Fatalf("rounds len = %d, want 1", len(rounds))
		}
	})

	t.Run("stop_after_settlement_cancels_admitted_round", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		ops := newOpsForFixture(f)
		cancelSvc := &CancelService{Queue: f.q}
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-settle-first",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete job-1", err)
		if comp.NextJobID == "" {
			t.Fatalf("expected round 2 admitted")
		}
		stop, err := ops.Stop(t.Context(), f.coord, workerrecords.Op{ID: "stop-1"}, f.worker.Name, "done", func(ctx context.Context, jobID string) error {
			_, cErr := cancelSvc.CancelForSession(ctx, "coord", jobID, "done")
			return cErr
		})
		testutil.FailErr(t, "ops.Stop after settlement", err)
		if stop.JobID != comp.NextJobID {
			t.Fatalf("stopped job = %q, want newly admitted %q", stop.JobID, comp.NextJobID)
		}
		job2, ok := f.q.Get(comp.NextJobID)
		if !ok || job2.Status != api.WorkerStatusCanceled {
			t.Fatalf("round 2 status = %+v, want canceled", job2)
		}
	})

	t.Run("den_cancel_job_racing_with_settlement_cancels_continuation", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		cancelSvc := &CancelService{Queue: f.q}
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-den-race",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		runningSnapshot, ok := f.q.Get(claimed.ID)
		if !ok || runningSnapshot.Status != api.WorkerStatusRunning {
			t.Fatalf("expected running snapshot")
		}
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete job-1", err)
		if comp.NextJobID == "" {
			t.Fatalf("expected continuation round 2")
		}
		res, err := cancelSvc.cancelImmediate(t.Context(), runningSnapshot, "coord", "person stop")
		testutil.FailErr(t, "cancelImmediate after race", err)
		if res.JobID != comp.NextJobID || res.Status != api.WorkerStatusCanceled {
			t.Fatalf("cancel result = %+v, want canceled %s", res, comp.NextJobID)
		}
		job2, ok := f.q.Get(comp.NextJobID)
		if !ok || job2.Status != api.WorkerStatusCanceled {
			t.Fatalf("job2 status = %+v, want canceled", job2)
		}
		w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.StopRequestedAt == "" {
			t.Fatalf("expected stop_requested_at set on worker row")
		}
	})

	t.Run("cancel_of_finished_earlier_job_reports_terminal_and_leaves_worker_running", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		cancelSvc := &CancelService{Queue: f.q}
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-early-finished",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete job-1", err)
		if comp.NextJobID == "" {
			t.Fatalf("expected round 2 admitted")
		}
		_, err = cancelSvc.CancelJob(t.Context(), claimed.ID, "late cancel")
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != WorkerCancelTerminalCode {
			t.Fatalf("CancelJob(finished) err = %v, want %s", err, WorkerCancelTerminalCode)
		}
		_, err = cancelSvc.CancelForSession(t.Context(), "coord", claimed.ID, "late cancel")
		if !errors.As(err, &reject) || reject.Code != WorkerCancelTerminalCode {
			t.Fatalf("CancelForSession(finished) err = %v, want %s", err, WorkerCancelTerminalCode)
		}
		job2, ok := f.q.Get(comp.NextJobID)
		if !ok || job2.Status != api.WorkerStatusPending {
			t.Fatalf("round 2 status = %+v, want pending untouched", job2)
		}
		w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.StopRequestedAt != "" {
			t.Fatalf("expected stop_requested_at empty after canceling finished earlier job, got %q", w.StopRequestedAt)
		}
	})
}

// Invariant I5: An instruction sent after a stop clears stop_requested_at;
// one already outstanding before the stop does not.
func TestNewInstructionClearsStopWhileOutstandingDoesNot(t *testing.T) {
	f := newSettlementFixture(t, 4)
	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-inst-stop",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
	_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-before-stop"}, f.worker.WorkerID, workerrecords.MessageSpec{Body: "earlier note"})
	testutil.FailErr(t, "append pre-stop message", err)
	_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "request stop", err)
	comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete after stop", err)
	if comp.NextJobID != "" {
		t.Fatalf("expected no next round while stopped, got %+v", comp)
	}
	w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "read worker", err)
	if w.StopRequestedAt == "" {
		t.Fatalf("expected stop_requested_at to remain set")
	}
	markJobDelivered(t, f, claimed.ID)
	job2 := api.WorkerTask{
		ID: "job-after-stop", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "resume", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-after-stop"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job2.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "carry on",
	})
	testutil.FailErr(t, "admit round after stop", err)
	w, err = f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "read worker after instruction", err)
	if w.StopRequestedAt != "" {
		t.Fatalf("expected new instruction to clear stop_requested_at, got %q", w.StopRequestedAt)
	}
	claimed2, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job2", err)
	comp2, err := f.q.store.CompleteJob(t.Context(), claimed2.ID, partialDeliveredResult("part 2"), claimed2.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete job2", err)
	if comp2.NextJobID == "" || comp2.NextRound != 3 {
		t.Fatalf("expected continuation round 3 after stop cleared, got %+v", comp2)
	}
}

// Invariant I5 (fourth review): A coordinator message sent while a round is
// stopping must not clear stop_requested_at or stop_requested_seq, and must not
// allow the closing round to continue. Recording the stop captures the worker's
// message sequence at stop time; only admitting a round clears both fields.
func TestMessageDuringStopDoesNotCancelStop(t *testing.T) {
	t.Run("stop_records_message_seq_and_ignores_append_message", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-msg-during-stop",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		pre, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-pre-stop"}, f.worker.WorkerID, workerrecords.MessageSpec{Body: "earlier note"})
		testutil.FailErr(t, "append pre-stop message", err)
		if pre.Seq != 1 {
			t.Fatalf("pre-stop seq = %d, want 1", pre.Seq)
		}
		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-during-stop"}, f.worker.WorkerID, workerrecords.MessageSpec{Body: "stop that and do this"})
		testutil.FailErr(t, "append message during stop", err)
		if post.Seq != 2 {
			t.Fatalf("post-stop seq = %d, want 2", post.Seq)
		}
		// Host fencing (RequestCancellation) while already stopping must preserve
		// the original stop_requested_seq so the post-stop instruction survives.
		_, err = f.q.RequestCancellation(t.Context(), claimed.ID)
		testutil.FailErr(t, "fence cancellation after message", err)

		w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker after message during stop", err)
		if w.StopRequestedAt == "" {
			t.Fatalf("expected stop_requested_at to remain set after AppendMessage while stopping")
		}
		if w.StopRequestedSeq != pre.Seq {
			t.Fatalf("stop_requested_seq = %d, want %d (preserved across host fencing)", w.StopRequestedSeq, pre.Seq)
		}

		// A second coordinator stop advances stop_requested_seq to the current sequence.
		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "second coordinator request stop", err)
		w, err = f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker after second coordinator stop", err)
		if w.StopRequestedSeq != post.Seq {
			t.Fatalf("stop_requested_seq after second stop = %d, want %d", w.StopRequestedSeq, post.Seq)
		}

		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("closing part"), claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete closing round", err)
		if comp.NextJobID != "" || comp.NextRound != 0 {
			t.Fatalf("closing stopped round must not admit a continuation after AppendMessage, got %+v", comp)
		}
		markJobDelivered(t, f, claimed.ID)

		// Admitting a round as host (e.g. settlement of a canceled round with a post-stop instruction)
		// clears both stop_requested_at and stop_requested_seq.
		job2 := api.WorkerTask{
			ID: "job-host-admit-after-stop", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
			ChildSessionID: "child", AgentType: "implementer", Prompt: "resume", Brief: "Ship the parser",
			ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}
		testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
		hostActor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleHost, PrincipalID: "settlement:cancel"}
		tx, err := f.db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin tx", err)
		_, err = f.records.AdmitRoundTx(t.Context(), tx, hostActor, "admit-host-after-stop", f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: job2.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "host AdmitRoundTx after stop", err)
		testutil.FailErr(t, "commit tx", tx.Commit())

		w, err = f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker after host admit", err)
		if w.StopRequestedAt != "" || w.StopRequestedSeq != 0 {
			t.Fatalf("expected host round admission to clear stop, got at=%q seq=%d", w.StopRequestedAt, w.StopRequestedSeq)
		}
	})

	t.Run("stop_before_any_message_records_zero_seq", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-stop-zero-seq",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.StopRequestedAt == "" {
			t.Fatalf("expected stop_requested_at set")
		}
		if w.StopRequestedSeq != 0 {
			t.Fatalf("stop_requested_seq = %d, want 0", w.StopRequestedSeq)
		}
	})
}

// Invariant I25 (fourth review): Unhandled results count only results the
// worker itself delivered (complete_leg provenance), excluding failed,
// canceled, and host-written results.
func TestResultsAheadIgnoresFailedCanceledAndHostWrittenResults(t *testing.T) {
	f := newSettlementFixture(t, 4)
	_, err := f.records.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "set-ahead-1"}, f.worker.WorkerID, 1)
	testutil.FailErr(t, "set results_ahead=1", err)

	// Round 1: fails (host writes a failed worker_results row).
	claimed1 := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-fail-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
	won, err := f.q.store.FailJob(t.Context(), claimed1, "boom", nil, "", "")
	testutil.FailErr(t, "fail round 1", err)
	if !won {
		t.Fatalf("expected FailJob to win")
	}
	markJobDelivered(t, f, claimed1.ID)

	// Round 2: host-ended complete_job with non-complete_leg provenance.
	job2 := api.WorkerTask{
		ID: "job-host-ended-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "retry", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-2"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job2.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "try again",
	})
	testutil.FailErr(t, "admit round 2", err)
	claimed2, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 2", err)
	_, err = f.q.store.CompleteJob(t.Context(), claimed2.ID, api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusFailed),
		Provenance: api.WorkerResultProvenanceSpendLimit,
		Summary:    "spend limit reached",
	}, claimed2.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete host-ended round 2", err)
	markJobDelivered(t, f, claimed2.ID)

	// Round 3: canceled (host writes a canceled worker_results row).
	job3 := api.WorkerTask{
		ID: "job-cancel-3", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "retry 2", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job3", f.q.store.InsertTask(t.Context(), job3))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-3"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job3.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "try once more",
	})
	testutil.FailErr(t, "admit round 3", err)
	cancelSvc := &CancelService{Queue: f.q}
	_, err = cancelSvc.CancelForSession(t.Context(), "coord", job3.ID, "stop")
	testutil.FailErr(t, "cancel round 3", err)
	markJobDelivered(t, f, job3.ID)

	// Round 4: worker delivers its first real partial result.
	// Unhandled count before round 4 settles must be 0, and after round 4 settles
	// must be 1 (<= results_ahead=1), so round 5 MUST be admitted.
	job4 := api.WorkerTask{
		ID: "job-real-4", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "go", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job4", f.q.store.InsertTask(t.Context(), job4))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-4"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job4.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "proceed",
	})
	testutil.FailErr(t, "admit round 4", err)
	frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "read round frame", err)
	if !ok || frame.UnhandledResults != 0 {
		t.Fatalf("round 4 frame.UnhandledResults = %d (ok=%v), want 0", frame.UnhandledResults, ok)
	}
	refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
	for _, inst := range frame.Instructions {
		refs = append(refs, workerrecords.MessageRef{WorkerID: f.worker.WorkerID, Seq: inst.Seq})
	}
	_, err = f.records.RecordReads(t.Context(), f.child, refs, workerrecords.ReadSourcePresented, "resp-round-4")
	testutil.FailErr(t, "record round 4 opening reads", err)
	claimed4, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 4", err)
	comp4, err := f.q.store.CompleteJob(t.Context(), claimed4.ID, partialDeliveredResult("real part 1"), claimed4.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 4", err)
	if comp4.NextJobID == "" || comp4.NextRefused != "" {
		t.Fatalf("round 4 with 1 delivered result and results_ahead=1 must continue, got %+v", comp4)
	}
	markJobDelivered(t, f, claimed4.ID)

	// Round 5: worker delivers its second real partial result -> 2 > 1 -> results_waiting.
	claimed5, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 5", err)
	comp5, err := f.q.store.CompleteJob(t.Context(), claimed5.ID, partialDeliveredResult("real part 2"), claimed5.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 5", err)
	if comp5.NextJobID != "" || comp5.NextRefused != api.WorkerRoundNextRefusedResultsWaiting {
		t.Fatalf("round 5 with 2 delivered results and results_ahead=1 must refuse results_waiting, got %+v", comp5)
	}
}

// Invariant I24: Limits belong to the worker, not the round.
func TestLimitsBelongToWorkerAcrossRounds(t *testing.T) {
	guard := loopguard.NewMemoryDoomLoopGuard()
	args := map[string]any{"command": "false"}
	fail := &api.InvocationFailure{Code: "COMMAND_FAILED"}
	testutil.FailErr(t, "record attempt 1", guard.RecordAttempt(t.Context(), "child", "resp-r1-1", "command", args, fail, false))
	testutil.FailErr(t, "record attempt 2", guard.RecordAttempt(t.Context(), "child", "resp-r1-2", "command", args, fail, false))
	testutil.FailErr(t, "record attempt 3", guard.RecordAttempt(t.Context(), "child", "resp-r2-1", "command", args, fail, false))
	allowed, count, _, err := guard.Check(t.Context(), "child", "resp-r2-2", "command", args, true, nil)
	testutil.FailErr(t, "check across round boundary", err)
	if allowed || count < 3 {
		t.Fatalf("expected repeat guard to carry across rounds and block: allowed=%v count=%d", allowed, count)
	}
	testutil.FailErr(t, "record success", guard.RecordAttempt(t.Context(), "child", "resp-r2-3", "command", args, nil, false))
	allowed, _, _, err = guard.Check(t.Context(), "child", "resp-r2-4", "command", args, true, nil)
	testutil.FailErr(t, "check after success", err)
	if !allowed {
		t.Fatalf("expected successful call to unblock repeat guard")
	}

	f := newSettlementFixture(t, 4)
	claimed1 := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-guard-ended",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
	comp1, err := f.q.store.CompleteJob(t.Context(), claimed1.ID, api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusFailed),
		Provenance: "stopped",
		Summary:    "repeat guard stopped round",
	}, claimed1.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete guard-ended job", err)
	if comp1.NextJobID != "" || comp1.NextRefused != "" {
		t.Fatalf("guard-ended round must admit nothing with no refusal, got %+v", comp1)
	}

	markJobDelivered(t, f, claimed1.ID)
	job2 := api.WorkerTask{
		ID: "job-guard-recovered", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "retry", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job2"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job2.ID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "try another way",
	})
	testutil.FailErr(t, "admit job2", err)
	claimed2, err := f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job2", err)
	comp2, err := f.q.store.CompleteJob(t.Context(), claimed2.ID, partialDeliveredResult("recovered and delivered part"), claimed2.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete job2", err)
	if comp2.NextJobID == "" || comp2.NextRound != 3 {
		t.Fatalf("recovered partial round must continue, got %+v", comp2)
	}
}

// Invariant I25: Attention bounds the chain.
func TestResultsAheadBoundsChain(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resultsAhead *int64
		wantLimit    int
	}{
		{name: "zero", resultsAhead: ptrInt64(0), wantLimit: 0},
		{name: "two", resultsAhead: ptrInt64(2), wantLimit: 2},
		{name: "default", resultsAhead: nil, wantLimit: int(workerrecords.DefaultResultsAhead)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			if tc.resultsAhead != nil {
				_, err := f.records.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "set-ahead"}, f.worker.WorkerID, *tc.resultsAhead)
				testutil.FailErr(t, "set results_ahead", err)
			}
			claimed := f.seedAndClaim(t, api.WorkerTask{
				ID:    "job-chain-1",
				Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			}, nil)

			for round := 1; round <= tc.wantLimit+1; round++ {
				frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
				testutil.FailErr(t, "read round frame", err)
				if !ok {
					t.Fatalf("round %d: expected active round frame", round)
				}
				if frame.ResultsAhead != int64(tc.wantLimit) || frame.UnhandledResults != int64(round-1) {
					t.Fatalf("round %d frame = (ahead=%d, unhandled=%d), want (%d, %d)",
						round, frame.ResultsAhead, frame.UnhandledResults, tc.wantLimit, round-1)
				}

				comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult(fmt.Sprintf("part %d", round)), claimed.ClaimToken, "", false, "", "", "")
				testutil.FailErr(t, fmt.Sprintf("complete round %d", round), err)
				markJobDelivered(t, f, claimed.ID)

				if round <= tc.wantLimit {
					if comp.NextJobID == "" || comp.NextRefused != "" {
						t.Fatalf("round %d: expected continuation, got %+v", round, comp)
					}
					claimed, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
					testutil.FailErr(t, fmt.Sprintf("claim round %d", round+1), err)
				} else if comp.NextJobID != "" || comp.NextRefused != api.WorkerRoundNextRefusedResultsWaiting {
					t.Fatalf("round %d: expected results_waiting refusal, got %+v", round, comp)
				}
			}

			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			_, err = f.records.AccountResult(t.Context(), f.coord, workerrecords.Op{ID: "acct-1"}, rounds[0].ResultID)
			testutil.FailErr(t, "account first result", err)
			roundsAfter, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "list rounds after account", err)
			if len(roundsAfter) != tc.wantLimit+1 {
				t.Fatalf("accounting must not start a round: got %d rounds, want %d", len(roundsAfter), tc.wantLimit+1)
			}
		})
	}

	t.Run("dealing_with_results_removes_bound", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_, err := f.records.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "set-one"}, f.worker.WorkerID, 1)
		testutil.FailErr(t, "set results_ahead=1", err)
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-keepup-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		for round := 1; round <= 4; round++ {
			comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult(fmt.Sprintf("part %d", round)), claimed.ClaimToken, "", false, "", "", "")
			testutil.FailErr(t, fmt.Sprintf("complete round %d", round), err)
			if comp.NextJobID == "" || comp.NextRefused != "" {
				t.Fatalf("round %d: expected continuation when keeping up, got %+v", round, comp)
			}
			markJobDelivered(t, f, claimed.ID)
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			_, err = f.records.AccountResult(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("acct-%d", round)}, rounds[round-1].ResultID)
			testutil.FailErr(t, "account result", err)
			claimed, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, fmt.Sprintf("claim round %d", round+1), err)
		}
	})
}

// Invariant I30: SetResultsAhead changes results_ahead in any worker state
// without side effects; the next settlement uses the updated value.
func TestSetResultsAheadWithoutSideEffects(t *testing.T) {
	f := newSettlementFixture(t, 4)
	ops := newOpsForFixture(f)

	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-adj-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)

	receipt, err := ops.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "adj-1"}, f.worker.Name, 0)
	testutil.FailErr(t, "SetResultsAhead while running", err)
	if receipt.Worker != f.worker.Name || receipt.ResultsAhead != 0 {
		t.Fatalf("adjust receipt = %+v, want worker=%s results_ahead=0", receipt, f.worker.Name)
	}
	stillRunning, ok := f.q.Get(claimed.ID)
	if !ok || stillRunning.Status != api.WorkerStatusRunning {
		t.Fatalf("running round must not be interrupted, status = %+v", stillRunning)
	}
	msgs, _, err := f.records.HistoryBounded(t.Context(), f.coord, f.worker.WorkerID, 0, 16, 4096)
	testutil.FailErr(t, "history", err)
	if len(msgs) != 0 {
		t.Fatalf("SetResultsAhead must send no message, got %d", len(msgs))
	}
	frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "round frame", err)
	if !ok || frame.ResultsAhead != 0 {
		t.Fatalf("frame.ResultsAhead = %d, want 0", frame.ResultsAhead)
	}

	comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 1", err)
	if comp.NextJobID != "" || comp.NextRefused != api.WorkerRoundNextRefusedResultsWaiting {
		t.Fatalf("expected results_waiting after lowering to 0, got %+v", comp)
	}

	_, err = ops.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "adj-2"}, f.worker.Name, 5)
	testutil.FailErr(t, "SetResultsAhead raise while stopped", err)
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "rounds after raise", err)
	if len(rounds) != 1 {
		t.Fatalf("raising results_ahead must not start a round, got %d rounds", len(rounds))
	}
	disps, err := f.records.Dispositions(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "dispositions after raise", err)
	for _, d := range disps {
		if d.ResultID == rounds[0].ResultID && d.AccountedAt != "" {
			t.Fatalf("SetResultsAhead must not account for results")
		}
	}

	_, err = f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close-w"}, f.worker.WorkerID, "done")
	testutil.FailErr(t, "close worker", err)
	_, err = ops.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "adj-3"}, f.worker.Name, 3)
	testutil.FailErr(t, "SetResultsAhead while closed", err)

	_, err = ops.SetResultsAhead(t.Context(), f.coord, workerrecords.Op{ID: "adj-neg"}, f.worker.Name, -1)
	if !errors.Is(err, workerrecords.ErrInvalidResultsAhead) {
		t.Fatalf("negative results_ahead err = %v, want ErrInvalidResultsAhead", err)
	}
}

func ptrInt64(v int64) *int64 { return &v }

// Invariant I3: across generated interleavings of completion, delivery, claim,
// and coordinator reads, no reader ever sees the worker neither working nor
// stopped, and no dependent job is ever claimed.
func TestSettlementInterleavingsPreserveWorkingStateAndBlockDependents(t *testing.T) {
	type step rune
	const (
		stepSettle  step = 'S'
		stepDeliver step = 'D'
		stepClaim   step = 'C'
		stepRead    step = 'R'
	)

	var schedules [][]step
	var gen func(cur []step, settled, delivered, claimed, reads int)
	gen = func(cur []step, settled, delivered, claimed, reads int) {
		if settled == 1 && delivered == 1 && claimed == 2 && reads == 2 {
			cp := append([]step(nil), cur...)
			schedules = append(schedules, cp)
			return
		}
		if settled == 0 {
			gen(append(cur, stepSettle), 1, delivered, claimed, reads)
		}
		if settled == 1 && delivered == 0 {
			gen(append(cur, stepDeliver), settled, 1, claimed, reads)
		}
		if claimed < 2 {
			gen(append(cur, stepClaim), settled, delivered, claimed+1, reads)
		}
		if reads < 2 {
			gen(append(cur, stepRead), settled, delivered, claimed, reads+1)
		}
	}
	gen(nil, 0, 0, 0, 0)
	if len(schedules) == 0 {
		t.Fatal("no schedules generated")
	}

	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}
	wantNextID := NextRoundJobID("job-1")

	for idx, sched := range schedules {
		t.Run(fmt.Sprintf("schedule_%02d_%s", idx, string(sched)), func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			claimed1 := f.seedAndClaim(t, api.WorkerTask{
				ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			}, nil)
			testutil.FailErr(t, "insert dependent", f.q.store.InsertTask(t.Context(), api.WorkerTask{
				ID: "job-dep", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
				AgentType: "repo-researcher", Prompt: "downstream", Brief: "downstream",
				ExecutionTarget: api.ExecutionTargetLocal,
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
				AfterWorkers:    []string{"job-1"},
			}))

			delivered := false
			round2Claimed := false

			checkCoordinatorView := func(at string) {
				t.Helper()
				sum, err := f.records.ReadStateSummary(t.Context(), f.coord, f.worker.WorkerID)
				testutil.FailErr(t, "read state summary "+at, err)
				if sum.LatestRound == nil {
					t.Fatalf("%s: missing latest round", at)
				}
				job, ok := f.q.Get(sum.LatestRound.JobID)
				if !ok || job == nil {
					t.Fatalf("%s: missing job %s", at, sum.LatestRound.JobID)
				}
				view := workerstate.Derive(workerstate.Facts{
					Latest: &workerstate.Round{
						Settled: sum.LatestRound.SettledAt != "",
						Queued:  job.Status == api.WorkerStatusPending,
					},
				})
				if view.State != workerstate.Working {
					t.Fatalf("%s: coordinator observed state=%s (reason=%s), want working", at, view.State, view.Reason)
				}
			}

			for pos, op := range sched {
				switch op {
				case stepSettle:
					comp, err := f.q.store.CompleteJob(t.Context(), claimed1.ID, partialResult, claimed1.ClaimToken, "", false, "", "", "")
					testutil.FailErr(t, "settle", err)
					if !comp.Committed || comp.NextJobID != wantNextID {
						t.Fatalf("settle = %+v, want next=%s", comp, wantNextID)
					}
				case stepDeliver:
					testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))
					delivered = true
				case stepClaim:
					got, err := f.q.ClaimNext(t.Context(), ClaimRequest{
						ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
					})
					if got != nil && got.ID == "job-dep" {
						t.Fatalf("step %d: dependent job-dep was claimed!", pos)
					}
					if !delivered || round2Claimed {
						if !errors.Is(err, ErrNoPendingJobs) {
							t.Fatalf("step %d: claim (delivered=%v round2Claimed=%v) = (%+v, %v), want ErrNoPendingJobs", pos, delivered, round2Claimed, got, err)
						}
					} else {
						testutil.FailErr(t, "claim round 2", err)
						if got.ID != wantNextID {
							t.Fatalf("step %d: claimed %s, want %s", pos, got.ID, wantNextID)
						}
						round2Claimed = true
					}
				case stepRead:
					checkCoordinatorView(fmt.Sprintf("step_%d", pos))
				}
			}
			checkCoordinatorView("final")
		})
	}
}

// Item 2: ClaimNext returns errors from Retry and Fail rather than dropping
// them and leaving the claimed job stranded in running.
func TestClaimNextReturnsRetryAndFailErrors(t *testing.T) {
	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}

	t.Run("retry_error_is_returned", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

		checkErr := errors.New("admission store unavailable")
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return "", checkErr
		}
		_, err = f.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_retry BEFORE UPDATE OF status ON worker_jobs
			WHEN NEW.id = '%s' AND NEW.status = 'pending'
			BEGIN SELECT RAISE(ABORT, 'injected retry write error'); END`, comp.NextJobID))
		testutil.FailErr(t, "install retry trigger", err)

		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if !errors.Is(err, checkErr) || err == nil {
			t.Fatalf("ClaimNext retry error = %v, want joined checkErr + retry write error", err)
		}
		if err.Error() == checkErr.Error() {
			t.Fatalf("ClaimNext dropped Retry error: got only %q", err.Error())
		}
	})

	t.Run("fail_error_is_returned", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return api.WorkerRoundNextRefusedApprovalWithdrawn, nil
		}
		_, err = f.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_refuse BEFORE UPDATE OF status ON worker_jobs
			WHEN NEW.id = '%s' AND NEW.status = 'failed'
			BEGIN SELECT RAISE(ABORT, 'injected fail write error'); END`, comp.NextJobID))
		testutil.FailErr(t, "install fail trigger", err)

		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if err == nil || errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("ClaimNext dropped Fail error: got %v", err)
		}
	})
}

// Decision D60 / Invariants I1 & I5: an instruction sent while its worker is
// stopping starts a round (started_by=instruction) when the stopped round
// settles and clears the stop, across every canceled-round settlement path
// including immediate stop. Pre-stop instructions alone never restart a stopped
// worker, and policy refusals are recorded without clearing the stop.
func TestStoppedRoundSettlementWithPostStopInstructions(t *testing.T) {
	t.Run("post_stop_instruction_on_running_round_admits_next_round_and_clears_stop", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)

		pre, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "pre-1"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "earlier waiting instruction",
		})
		testutil.FailErr(t, "append pre-stop", err)

		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "request cancellation", err)

		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "post-1"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "stop that and do this",
		})
		testutil.FailErr(t, "append post-stop", err)

		// Stop remains recorded until the new round is admitted at settlement.
		wBefore, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker before cancel settle", err)
		if !wBefore.StopRequestedAt.Valid || !wBefore.StopRequestedSeq.Valid || wBefore.StopRequestedSeq.Int64 != pre.Seq {
			t.Fatalf("stop before settle = (at=%v seq=%v), want valid seq=%d", wBefore.StopRequestedAt, wBefore.StopRequestedSeq, pre.Seq)
		}

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
			Status:     string(api.WorkerStatusCanceled),
			Provenance: api.WorkerResultProvenanceStopped,
		}))

		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after cancel settle", err)
		wantNextJob := NextRoundJobID("job-1")
		if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" ||
			rounds[1].JobID != wantNextJob || rounds[1].StartedBy != api.WorkerRoundStartedByInstruction {
			t.Fatalf("rounds = %+v, want round 1 next=2 and round 2 job=%s started_by=instruction", rounds, wantNextJob)
		}

		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker after cancel settle", err)
		if wAfter.StopRequestedAt.Valid || wAfter.StopRequestedSeq.Valid {
			t.Fatalf("stop not cleared after round 2 admission: at=%v seq=%v", wAfter.StopRequestedAt, wAfter.StopRequestedSeq)
		}

		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "round 2 frame", err)
		if !ok || frame.Ordinal != 2 || len(frame.Instructions) != 2 ||
			frame.Instructions[0].Seq != pre.Seq || frame.Instructions[1].Seq != post.Seq {
			t.Fatalf("round 2 opening = %+v (ok=%v), want [%d %d]", frame.Instructions, ok, pre.Seq, post.Seq)
		}

		sb, admitted, err := f.records.SettlementRoundStartedBy(t.Context(), wantNextJob)
		testutil.FailErr(t, "settlement started by", err)
		if !admitted || sb != api.WorkerRoundStartedByInstruction {
			t.Fatalf("SettlementRoundStartedBy = (%q, %v), want (instruction, true)", sb, admitted)
		}

		// Repeat FinishCanceled is a no-op and admits no third round.
		testutil.FailErr(t, "repeat finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))
		rounds2, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after repeat", err)
		if len(rounds2) != 2 {
			t.Fatalf("repeat FinishCanceled admitted extra round: %+v", rounds2)
		}
	})

	t.Run("immediate_stop_on_pending_round_with_post_stop_instruction_admits_next_round", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_, err := f.q.Enqueue(t.Context(), api.WorkerTask{
			ID:              "job-1",
			ProjectID:       testdbseed.DefaultProjectID,
			ParentSessionID: f.coord.SessionID,
			ChildSessionID:  f.child.SessionID,
			AgentType:       "repo-researcher",
			Prompt:          "initial work",
			Brief:           "Inspect parser",
			ExecutionTarget: api.ExecutionTargetLocal,
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
		})
		testutil.FailErr(t, "enqueue job-1", err)
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: "job-1", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 1", err)

		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "post-imm"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "redirect immediately",
		})
		testutil.FailErr(t, "append post-stop", err)

		testutil.FailErr(t, "immediate cancel", f.q.Cancel(t.Context(), "job-1", nil))

		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after immediate cancel", err)
		if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[1].StartedBy != api.WorkerRoundStartedByInstruction {
			t.Fatalf("rounds = %+v, want round 2 started_by=instruction", rounds)
		}
		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker after immediate cancel", err)
		if wAfter.StopRequestedAt.Valid || wAfter.StopRequestedSeq.Valid {
			t.Fatalf("stop not cleared on immediate stop admission: at=%v seq=%v", wAfter.StopRequestedAt, wAfter.StopRequestedSeq)
		}
		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "round 2 frame", err)
		if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != post.Seq {
			t.Fatalf("round 2 opening = %+v, want [%d]", frame.Instructions, post.Seq)
		}
	})

	t.Run("pre_stop_instruction_only_leaves_worker_stopped", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		pre, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "pre-only"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "sent before stop",
		})
		testutil.FailErr(t, "append pre-stop", err)
		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "request cancellation", err)

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 1 || rounds[0].NextRound != 0 {
			t.Fatalf("pre-stop instruction restarted stopped worker: %+v", rounds)
		}
		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker", err)
		if !wAfter.StopRequestedAt.Valid {
			t.Fatal("stop cleared without admitting a round")
		}
		out, err := f.records.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes,
		})
		testutil.FailErr(t, "outstanding", err)
		if len(out.Messages) != 1 || out.Messages[0].Seq != pre.Seq {
			t.Fatalf("pre-stop outstanding = %+v, want [%d]", out.Messages, pre.Seq)
		}
	})

	t.Run("blocked_post_stop_instruction_starts_nothing", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "request cancellation", err)
		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "post-blk"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "screened post-stop",
		})
		testutil.FailErr(t, "append post-stop", err)
		testutil.FailErr(t, "block post-stop", f.records.RecordBlock(t.Context(), f.child, f.worker.WorkerID, post.Seq, workerrecords.BlockReasonScreened))

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 1 || rounds[0].NextRound != 0 {
			t.Fatalf("blocked post-stop instruction admitted round: %+v", rounds)
		}
	})

	t.Run("post_stop_instruction_policy_refusal_records_next_refused_and_keeps_stop", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return api.WorkerRoundNextRefusedSpendLimit, nil
		}
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "request cancellation", err)
		_, err = f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "post-ref"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "new direction",
		})
		testutil.FailErr(t, "append post-stop", err)

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 1 || rounds[0].NextRound != 0 || rounds[0].NextRefused != api.WorkerRoundNextRefusedSpendLimit {
			t.Fatalf("rounds = %+v, want next_refused=spend_limit", rounds)
		}
		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker", err)
		if !wAfter.StopRequestedAt.Valid {
			t.Fatal("stop cleared despite refusal")
		}
	})

	t.Run("second_coordinator_stop_after_message_starts_nothing", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "first coordinator stop", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "request cancellation", err)
		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-between-stops"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "do this instead",
		})
		testutil.FailErr(t, "append message between stops", err)
		// Coordinator stops again: stop_requested_seq advances past post.Seq,
		// so settling the canceled round starts nothing.
		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "second coordinator stop", err)

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
			Status:     string(api.WorkerStatusCanceled),
			Provenance: api.WorkerResultProvenanceStopped,
		}))

		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after second stop", err)
		if len(rounds) != 1 || rounds[0].NextRound != 0 {
			t.Fatalf("second coordinator stop still started a round: %+v", rounds)
		}
		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker after second stop", err)
		if !wAfter.StopRequestedAt.Valid || !wAfter.StopRequestedSeq.Valid || wAfter.StopRequestedSeq.Int64 != post.Seq {
			t.Fatalf("stop after second stop = (at=%v seq=%v), want valid seq=%d", wAfter.StopRequestedAt, wAfter.StopRequestedSeq, post.Seq)
		}
		out, err := f.records.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes,
		})
		testutil.FailErr(t, "outstanding after second stop", err)
		if len(out.Messages) != 1 || out.Messages[0].Seq != post.Seq {
			t.Fatalf("outstanding = %+v, want [%d]", out.Messages, post.Seq)
		}
	})

	t.Run("fencing_retry_after_message_preserves_stop_seq_and_starts_one_round", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_ = f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-1",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "coordinator stop", err)
		post, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-before-fence"}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: "stop that and do this",
		})
		testutil.FailErr(t, "append post-stop message", err)
		// Host fencing runs (and retries) after the post-stop message was stored;
		// stop_requested_seq must stay at 0 so the message still starts one round.
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "first fence", err)
		_, err = f.q.RequestCancellation(t.Context(), "job-1")
		testutil.FailErr(t, "second fence retry", err)

		wBefore, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker after fence retries", err)
		if !wBefore.StopRequestedAt.Valid || !wBefore.StopRequestedSeq.Valid || wBefore.StopRequestedSeq.Int64 != 0 {
			t.Fatalf("stop after fence retries = (at=%v seq=%v), want valid seq=0", wBefore.StopRequestedAt, wBefore.StopRequestedSeq)
		}

		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
			Status:     string(api.WorkerStatusCanceled),
			Provenance: api.WorkerResultProvenanceStopped,
		}))

		rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "rounds after fence retry settle", err)
		if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[1].StartedBy != api.WorkerRoundStartedByInstruction {
			t.Fatalf("rounds = %+v, want round 2 started_by=instruction", rounds)
		}
		wAfter, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
		testutil.FailErr(t, "worker after settle", err)
		if wAfter.StopRequestedAt.Valid || wAfter.StopRequestedSeq.Valid {
			t.Fatalf("stop not cleared after round 2 admission: at=%v seq=%v", wAfter.StopRequestedAt, wAfter.StopRequestedSeq)
		}
		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "round 2 frame", err)
		if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != post.Seq {
			t.Fatalf("round 2 opening = %+v, want [%d]", frame.Instructions, post.Seq)
		}
	})
}

// Invariant I39 (D5): a continuation job whose admission check errors at claim
// backs off using retry_not_before_ms so a healthy job behind it is claimed
// instead of being starved.
func TestClaimNextBacksOffOnAdmissionCheckErrorAndRunsHealthyJobBehindIt(t *testing.T) {
	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}

	f := newSettlementFixture(t, 4)
	claimed1 := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
	comp, err := f.q.store.CompleteJob(t.Context(), claimed1.ID, partialResult, claimed1.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 1", err)
	testutil.FailErr(t, "deliver round 1", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

	// Enqueue a healthy job behind the continuation job.
	healthyID, err := f.q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ID: "healthy-job", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "researcher", ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "healthy work", Brief: "healthy work",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue healthy job", err)

	checkErr := errors.New("admission read failed")
	failCheck := true
	f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
		if failCheck {
			return "", checkErr
		}
		return "", nil
	}

	req := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
	got, err := f.q.ClaimNext(t.Context(), req)
	if err != nil {
		// If ClaimNext surfaces the transient error after backing off the failing job,
		// the next claim must pick the healthy job behind it.
		got, err = f.q.ClaimNext(t.Context(), req)
	}
	testutil.FailErr(t, "claim healthy job behind failing continuation", err)
	if got.ID != healthyID {
		t.Fatalf("claimed %q, want healthy job %q", got.ID, healthyID)
	}
	failingTask, ok := f.q.Get(comp.NextJobID)
	if !ok || failingTask.Status != api.WorkerStatusPending {
		t.Fatalf("failing continuation task = %+v, want pending", failingTask)
	}
	if failingTask.Failure == nil || failingTask.Failure.RetryNotBeforeMs <= 0 {
		t.Fatalf("failing continuation failure = %+v, want retry_not_before_ms > 0", failingTask.Failure)
	}

	// Once the backoff passes and the check succeeds, the continuation job runs.
	failCheck = false
	retryAt := time.UnixMilli(failingTask.Failure.RetryNotBeforeMs).Add(time.Second)
	f.q.store.now = func() time.Time { return retryAt }
	resumed, err := f.q.ClaimNext(t.Context(), req)
	testutil.FailErr(t, "claim continuation after backoff and recovery", err)
	if resumed.ID != comp.NextJobID {
		t.Fatalf("resumed job = %q, want %q", resumed.ID, comp.NextJobID)
	}
}
