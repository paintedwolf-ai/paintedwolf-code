package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

		if _, err := RenderWorkerContinuationEntry(t.Context(), contExec.Injects, nil, "parent-1", api.WorkerRoundStartedByDispatch); err == nil {
			t.Fatal("RenderWorkerContinuationEntry accepted dispatch started_by")
		}
		if _, err := RenderWorkerContinuationEntry(t.Context(), contExec.Injects, nil, "parent-1", ""); err == nil {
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
