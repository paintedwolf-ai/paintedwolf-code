package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func partialDeliveredResult(summary string) api.WorkerResult {
	return api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusPartial),
		Provenance: workerstate.ResultProvenanceCompleteLeg,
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
	reader := workerops.Reader{
		Records: f.records,
		Jobs:    workerJobFactsReader{q: f.q},
	}
	return &workerops.Service{
		Reader:  reader,
		Release: f.q.ReleaseAdmitted,
	}
}

type workerJobFactsReader struct {
	q *SQLQueue
}

func (r workerJobFactsReader) Jobs(_ context.Context, ids []string) (map[string]workerops.JobFact, error) {
	out := make(map[string]workerops.JobFact, len(ids))
	for _, id := range ids {
		if task, ok := r.q.Get(id); ok && task != nil {
			f := workerops.JobFact{
				Status: task.Status,
			}
			if task.Result != nil && task.Result.CompletionReport != nil {
				f.ReportedStatus = task.Result.CompletionReport.LegStatus
			}
			out[id] = f
		}
	}
	return out, nil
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
			if eval.Status != string(api.WorkerSummaryStatusPartial) || eval.HintCode != "" {
				t.Fatalf("empty partial eval = (status=%q, hint=%q), want partial with no hint", eval.Status, eval.HintCode)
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
			if !ok || got.Result == nil || got.Result.ChangeReport == nil {
				t.Fatalf("expected stored result with change report, got %+v", got)
			}
			if len(got.Result.ChangeReport.ChangedPaths) != 0 || got.Result.ChangeReport.WorkspaceDirty {
				t.Fatalf("expected empty change report, got %+v", got.Result.ChangeReport)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" {
				t.Fatalf("expected continuation admitted after empty partial, got %+v", rounds)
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
		// Snapshot task while still running (as CancelJob / AbortAllWorkers observes it),
		// then let CompleteJob commit round 2 before cancelImmediate runs.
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

		// Aiming CancelJob or CancelForSession at the already-finished earlier job
		// must report WORKER_CANCEL_TERMINAL and leave round 2 and stop_requested_at untouched.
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

	t.Run("new_instruction_clears_stop_while_outstanding_does_not", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{
			ID:    "job-inst-stop",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}, nil)
		// Send an instruction while round 1 is running (already outstanding before stop).
		_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-before-stop"}, f.worker.WorkerID, workerrecords.MessageSpec{Body: "earlier note"})
		testutil.FailErr(t, "append pre-stop message", err)
		// Record stop on worker row.
		_, err = f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "request stop", err)
		// Settlement must admit nothing despite the outstanding instruction.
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
		// A new coordinator instruction starting a round clears stop_requested_at.
		markJobDelivered(t, f, claimed.ID)
		job2 := api.WorkerTask{
			ID: "job-after-stop", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
			ChildSessionID: "child", AgentType: "implementer", Prompt: "resume", Brief: "Ship the parser",
			ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}
		testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-after-stop"}, f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: job2.ID, StartedBy: workerrecords.StartedByInstruction, ExecutionTarget: "local", Instruction: "carry on",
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
	})
}

// Invariant I24: Limits belong to the worker, not the round. The repeat guard
// carries counts across rounds of the same worker child session and keeps its
// own resolution resets. A round ended by the host admits nothing; a round
// where the guard refused an earlier call and the worker then delivered partial
// continues normally.
func TestLimitsBelongToWorkerAcrossRounds(t *testing.T) {
	guard := loopguard.NewMemoryDoomLoopGuard(3)
	// Round 1 records 2 identical failures on child session.
	if blocked, _ := guard.Record("child", "command", `{"cmd":"false"}`, false); blocked {
		t.Fatalf("call 1 should not trip guard")
	}
	if blocked, _ := guard.Record("child", "command", `{"cmd":"false"}`, false); blocked {
		t.Fatalf("call 2 should not trip guard")
	}
	// Round 2 starts on the same child session without resetting the guard: the
	// 3rd identical failure trips the guard immediately across the round boundary.
	if blocked, _ := guard.Record("child", "command", `{"cmd":"false"}`, false); !blocked {
		t.Fatalf("call 3 across round boundary must trip guard")
	}
	// The guard's own reset on success stays intact.
	if blocked, _ := guard.Record("child", "command", `{"cmd":"false"}`, true); blocked {
		t.Fatalf("successful call must clear repeat count")
	}
	if blocked, _ := guard.Record("child", "command", `{"cmd":"false"}`, false); blocked {
		t.Fatalf("first failure after success should not trip guard")
	}

	// A round ended by the guard (not a complete_leg delivery) admits nothing.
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

	// A round in which the guard refused an earlier call and the worker then
	// delivered partial with complete_leg DOES admit a continuation round.
	markJobDelivered(t, f, claimed1.ID)
	job2 := api.WorkerTask{
		ID: "job-guard-recovered", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		ChildSessionID: "child", AgentType: "implementer", Prompt: "retry", Brief: "Ship the parser",
		ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "insert job2", f.q.store.InsertTask(t.Context(), job2))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job2"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: job2.ID, StartedBy: workerrecords.StartedByInstruction, ExecutionTarget: "local", Instruction: "try another way",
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

// Invariant I25: Attention bounds the chain. For every results_ahead value N
// from zero up and for the default, with no coordinator act a worker delivers
// N + 1 results and stops with results_waiting. Dealing with results as they
// arrive removes the bound; dealing with a result never restarts a stopped worker.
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
				} else {
					if comp.NextJobID != "" || comp.NextRefused != workerstate.RefusalResultsWaiting {
						t.Fatalf("round %d: expected results_waiting refusal, got %+v", round, comp)
					}
				}
			}

			// Dealing with a result while stopped does NOT restart the worker.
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

// Invariant I30: adjust_worker changes results_ahead in any worker state
// without interrupting a running round, sending a message, accounting for a
// result, or starting/stopping a round; the next settlement uses the current value.
func TestAdjustWorkerSettingsWithoutSideEffects(t *testing.T) {
	f := newSettlementFixture(t, 4)
	ops := newOpsForFixture(f)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register worker tools", RegisterWorkerTools(reg, WorkerToolDeps{
		Ops: ops, Queue: f.q, Plan: plantest.New(t, plantest.Deps(f.records)),
	}))
	tctx := tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "adj-1"},
	}

	claimed := f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-adj-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)

	// Lower results_ahead to 0 while round 1 is running: must not interrupt round 1.
	raw, err := reg.Run(t.Context(), AdjustWorkerTool, map[string]any{"worker": f.worker.Name, "results_ahead": float64(0)}, tctx)
	testutil.FailErr(t, "adjust_worker while running", err)
	var receipt workerops.AdjustReceipt
	testutil.FailErr(t, "decode adjust receipt", json.Unmarshal([]byte(raw), &receipt))
	if receipt.Worker != f.worker.Name || receipt.ResultsAhead != 0 {
		t.Fatalf("adjust receipt = %+v, want worker=%s results_ahead=0", receipt, f.worker.Name)
	}
	stillRunning, ok := f.q.Get(claimed.ID)
	if !ok || stillRunning.Status != api.WorkerStatusRunning {
		t.Fatalf("running round must not be interrupted, status = %+v", stillRunning)
	}
	// Verify no message was written.
	msgs, _, err := f.records.HistoryBounded(t.Context(), f.coord, f.worker.WorkerID, 0, 16, 4096)
	testutil.FailErr(t, "history", err)
	if len(msgs) != 0 {
		t.Fatalf("adjust_worker must send no message, got %d", len(msgs))
	}
	// Round frame reflects the updated results_ahead immediately.
	frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "round frame", err)
	if !ok || frame.ResultsAhead != 0 {
		t.Fatalf("frame.ResultsAhead = %d, want 0", frame.ResultsAhead)
	}

	// Next settlement uses the lowered value (0) and stops with results_waiting.
	comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialDeliveredResult("part 1"), claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete round 1", err)
	if comp.NextJobID != "" || comp.NextRefused != workerstate.RefusalResultsWaiting {
		t.Fatalf("expected results_waiting after lowering to 0, got %+v", comp)
	}

	// Raising results_ahead while stopped leaves the worker stopped and accounts for nothing.
	tctx.Identity.ToolCallID = "adj-2"
	_, err = reg.Run(t.Context(), AdjustWorkerTool, map[string]any{"worker": f.worker.Name, "results_ahead": float64(5)}, tctx)
	testutil.FailErr(t, "adjust_worker raise while stopped", err)
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "rounds after raise", err)
	if len(rounds) != 1 {
		t.Fatalf("raising results_ahead must not start a round, got %d rounds", len(rounds))
	}
	disps, err := f.records.Dispositions(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "dispositions after raise", err)
	if disps[rounds[0].ResultID].AccountedAt != "" {
		t.Fatalf("adjust_worker must not account for results")
	}

	// Works in closed state too ("in any worker state").
	_, err = f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close-w"}, f.worker.WorkerID, "done")
	testutil.FailErr(t, "close worker", err)
	tctx.Identity.ToolCallID = "adj-3"
	_, err = reg.Run(t.Context(), AdjustWorkerTool, map[string]any{"worker": f.worker.Name, "results_ahead": float64(3)}, tctx)
	testutil.FailErr(t, "adjust_worker while closed", err)

	// Negative results_ahead is rejected with TOOL_ARGS_INVALID.
	tctx.Identity.ToolCallID = "adj-neg"
	_, err = reg.Run(t.Context(), AdjustWorkerTool, map[string]any{"worker": f.worker.Name, "results_ahead": float64(-1)}, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != "TOOL_ARGS_INVALID" {
		t.Fatalf("negative results_ahead err = %v, want TOOL_ARGS_INVALID", err)
	}
}

func ptrInt64(v int64) *int64 { return &v }
