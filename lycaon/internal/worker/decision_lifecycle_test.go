package worker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPendingDecisionControlsDurableWorkerCompletion(t *testing.T) {
	for _, status := range []string{"partial", "complete", "needs_decision"} {
		t.Run(status, func(t *testing.T) {
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			testdbseed.InsertChildSession(t, database, "child", "parent")
			queue := NewSQLServices(database, 1).Queue
			jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "Implement the backend", Brief: "Implement the backend",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue worker", err)
			claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim worker", err)
			branch := filepath.Join(testbaseline.DataDir(t, database), "worker-branches", jobID)
			_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET child_session_id = ?, workspace_relpath = ? WHERE id = ?`, "child", "worker-branches/"+jobID, jobID)
			testutil.FailErr(t, "bind child", err)
			testdbseed.InsertWorkerRound(t, database, jobID)
			decisions := sessiondecisions.NewSQL(database)
			if _, putErr := decisions.Put(t.Context(), api.WorkerDecisionRequest{
				ChildSessionID: "child", WorkerID: jobID, Question: "Choose the contract", Options: []string{"A", "B"},
			}); putErr != nil {
				testutil.FailErr(t, "request decision", putErr)
			}
			won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: status, Summary: "Waiting for a decision"})
			testutil.FailErr(t, "settle worker", err)
			job, ok := NewSQLServices(database, 1).Queue.reads.Get(jobID)
			if !won || !ok || job.Status != api.WorkerStatusHeld || job.Result == nil || job.Result.Status != "needs_decision" || job.MergeStatus != "" || job.WorkspaceRoot != branch {
				t.Fatalf("decision lifecycle after reopen: won=%v job=%+v", won, job)
			}
			var attemptStatus string
			testutil.FailErr(t, "read attempt", database.QueryRowContext(t.Context(), `SELECT status FROM worker_attempts WHERE worker_job_id = ?`, jobID).Scan(&attemptStatus))
			if attemptStatus != "suspended" {
				t.Fatalf("attempt = %s, want suspended", attemptStatus)
			}
			spent, _, err := queue.reads.AttemptsSpent(t.Context(), jobID)
			testutil.FailErr(t, "count attempts", err)
			if spent != 0 {
				t.Fatalf("a question spent %d attempts", spent)
			}
			decision, _, err := decisions.Get(t.Context(), "child")
			testutil.FailErr(t, "reload decision", err)
			resolver := NewSQLDecisionResolver(sessionstore.NewSQL(database), queue)
			verifyResumedOutcome(t, queue, decisions, resolver, decision, job)
		})
	}
}

func verifyResumedOutcome(t *testing.T, queue *SQLQueue, decisions sessiondecisions.Store, resolver *SQLDecisionResolver, decision api.WorkerDecisionRequest, held *api.WorkerTask) {
	t.Helper()
	ctx := t.Context()
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: queue.reads, Decisions: decisions, Digests: workeroutcomes.NewDigests()})
	sink := &invariantMockSessions{}
	bridge := SessionOutcomeBridge{Workers: sink, State: sink, Closure: sink, Results: results}
	deliver := func(status api.WorkerSummaryStatus, claim *api.WorkerTask) {
		t.Helper()
		input, ok, err := results.TaskByID(ctx, held.ID)
		if err != nil || !ok {
			t.Fatalf("worker task unavailable: ok=%v err=%v", ok, err)
		}
		bridge.scheduleParentWake(ctx, input, held.ID, string(status))
		env := sink.terminalEnvelope
		if env.Subject != held.ID || env.WorkerAttempt != claim.Attempt || env.HasWorkerDecision() != (status == api.WorkerSummaryStatusNeedsDecision) {
			t.Fatalf("attempt %d guidance = %+v", claim.Attempt, env)
		}
	}
	deliver(api.WorkerSummaryStatusNeedsDecision, held)
	reads := 0
	results.SetResultNotices(func(ctx context.Context, id string) (*anchor.FinishedWorker, int, error) {
		reads++
		task, ok := queue.reads.Get(id)
		if !ok {
			t.Fatal("missing worker during observation")
		}
		if reads == 1 {
			testutil.FailErr(t, "answer decision", resolver.Resolve(ctx, decision, api.Message{Role: api.MessageRoleUser, Content: "A"}))
		}
		return &anchor.FinishedWorker{LegStatus: api.WorkerTaskLegStatus(*task)}, task.Attempt, nil
	})
	obs, err := results.ObserveCompletion(ctx, held.ParentSessionID, held.ID)
	testutil.FailErr(t, "observe resumed job", err)
	if reads != 2 || obs.Facts.DecisionPending {
		t.Fatalf("reads=%d observation=%+v", reads, obs)
	}
	resumed, ok := queue.reads.Get(held.ID)
	if !ok || resumed.Status != api.WorkerStatusPending || resumed.Result != nil || resumed.WorkspaceRoot != held.WorkspaceRoot {
		t.Fatalf("answered worker did not resume: %+v", resumed)
	}
	_, pending, err := decisions.Get(ctx, held.ChildSessionID)
	testutil.FailErr(t, "read resolved decision", err)
	if pending {
		t.Fatal("answered decision remains pending")
	}
	before, err := queue.reads.ParentGeneration(ctx, held.ParentSessionID)
	testutil.FailErr(t, "read pending generation", err)
	claim, err := queue.ClaimNext(ctx, ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "reclaim worker", err)
	after, err := queue.reads.ParentGeneration(ctx, held.ParentSessionID)
	testutil.FailErr(t, "read claim generation", err)
	if claim == nil || claim.ID != held.ID || held.Attempt <= 0 || claim.Attempt <= held.Attempt || after <= before {
		t.Fatalf("resumed claim=%+v prior attempt=%d generation=%d→%d", claim, held.Attempt, before, after)
	}
	won, err := queue.Complete(ctx, claim, api.WorkerResult{Status: "complete", Summary: "Answered"})
	testutil.FailErr(t, "complete resumed claim", err)
	if !won {
		t.Fatal("resumed claim lost")
	}
	deliver(api.WorkerSummaryStatusComplete, claim)
}

func TestDecisionResolutionDistinguishesJobStateFromChangedQuestion(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child", "parent")
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs(id, project_id, parent_session_id, child_session_id, agent_type, status, hold_reason, prompt, brief, created_at) VALUES ('job', ?, 'parent', 'child', 'implementer', 'held', 'decision', 'work', 'work', ?)`, testdbseed.DefaultProjectID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert held job", err)
	testdbseed.InsertWorkerRound(t, database, "job")
	decisions := sessiondecisions.NewSQL(database)
	if _, putErr := decisions.Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: "job", Question: "Choose", Options: []string{"A", "B"}}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}
	decision, _, err := decisions.Get(t.Context(), "child")
	testutil.FailErr(t, "read decision", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', hold_reason = '' WHERE id = 'job'`)
	testutil.FailErr(t, "mark job terminal", err)
	resolver := NewSQLDecisionResolver(sessionstore.NewSQL(database), NewSQLServices(database, 1).Queue)
	err = resolver.Resolve(t.Context(), decision, api.Message{Role: api.MessageRoleUser, Content: "A"})
	var stateErr *DecisionStateError
	if !errors.As(err, &stateErr) || stateErr.Status != "complete" || errors.Is(err, errDecisionChanged) {
		t.Fatalf("unchanged decision returned %v", err)
	}
	decision.Question = "A different question"
	if err := resolver.Resolve(t.Context(), decision, api.Message{Role: api.MessageRoleUser, Content: "A"}); !errors.Is(err, errDecisionChanged) {
		t.Fatalf("changed question returned %v", err)
	}
}
