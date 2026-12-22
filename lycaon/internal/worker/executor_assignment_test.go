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
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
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

type stubSettlementRounds map[string]bool

func (m stubSettlementRounds) AdmittedBySettlement(_ context.Context, jobID string) (bool, error) {
	return m[jobID], nil
}

func TestContinuationEntryStoredOnceAcrossRetries(t *testing.T) {
	t.Run("first_attempt_submits_host_continuation_entry", func(t *testing.T) {
		runner := &continuationTrackingRunner{}
		exec := newTestWorkerExecutor(t, runner)
		exec.SettlementRounds = stubSettlementRounds{"job-2": true}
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

	t.Run("retry_reuses_persisted_continuation_entry", func(t *testing.T) {
		runner := &continuationTrackingRunner{}
		runner.messages = []api.Message{
			{ID: "cont-1", Role: api.MessageRoleUser, WorkerID: "job-2", Content: "stored entry", Kind: api.MessageKindWorkerContinuation},
		}
		exec := newTestWorkerExecutor(t, runner)
		exec.SettlementRounds = stubSettlementRounds{"job-2": true}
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
