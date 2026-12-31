package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type cancellationOutcomeRecorder struct {
	discardOutcomeRecorder
	results  []api.WorkerResult
	failures int
}

func (r *cancellationOutcomeRecorder) OnWorkerComplete(_ context.Context, _ string, result api.WorkerResult) error {
	r.results = append(r.results, result)
	return nil
}

func (r *cancellationOutcomeRecorder) OnWorkerFailed(context.Context, string, error) error {
	r.failures++
	return nil
}

func TestCanceledOutcomeRetainsItsResultAcrossDeliveryRetry(t *testing.T) {
	for _, hasReport := range []bool{false, true} {
		t.Run(map[bool]string{false: "host-only", true: "change-report"}[hasReport], func(t *testing.T) {
			queue := &acknowledgementQueue{SQLQueue: newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent"), ackError: errors.New("acknowledgement unavailable")}
			id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
				Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
			})
			testutil.FailErr(t, "enqueue cancellation", err)
			want := api.WorkerResult{Status: "canceled", Response: "canceled"}
			var result *api.WorkerResult
			if hasReport {
				want.Summary = "Stopped with one unpromoted change"
				want.ChangeReport = &api.WorkerChangeReport{ChangedPaths: []string{"README.md"}, ReceiptCount: 1}
				result = &want
			}
			testutil.FailErr(t, "cancel worker", queue.Cancel(t.Context(), id, result))
			task, ok := queue.reads.Get(id)
			if !ok || task.Result == nil {
				t.Fatal("canceled worker missing")
			}
			if !hasReport {
				report := task.Result.ChangeReport
				if task.Result.Summary == "" || report == nil || report.WorkspaceDirty || len(report.ChangedPaths) != 0 {
					t.Fatalf("host cancellation report=%+v", task.Result)
				}
				want.Summary = task.Result.Summary
				want.ChangeReport = report
			}
			recorder := &cancellationOutcomeRecorder{}
			poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
			if err := poller.Outcomes.deliver(t.Context(), *task); !errors.Is(err, queue.ackError) {
				t.Fatalf("delivery error=%v", err)
			}
			queue.ackError = nil
			testutil.FailErr(t, "retry canceled outcome", poller.Outcomes.deliver(t.Context(), *task))
			if recorder.failures != 0 || len(recorder.results) != 2 {
				t.Fatalf("results=%d failures=%d", len(recorder.results), recorder.failures)
			}
			for _, got := range recorder.results {
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("canceled outcome=%+v want=%+v", got, want)
				}
			}
		})
	}
}

type acknowledgementQueue struct {
	*SQLQueue
	ackError error
}

func (q *acknowledgementQueue) MarkOutcomeDeliveredFor(ctx context.Context, id string, kind OutcomeKind, outcomeID string) (bool, error) {
	if q.ackError != nil {
		return false, q.ackError
	}
	return q.SQLQueue.MarkOutcomeDeliveredFor(ctx, id, kind, outcomeID)
}

type acknowledgementRecorder struct {
	discardOutcomeRecorder
	tasks     WorkerTasks
	released  int
	pending   int
	readError error
}

func (r *acknowledgementRecorder) OnOutcomeDelivered(ctx context.Context, _ api.WorkerTask) {
	items, err := r.tasks.ListPendingOutcomes(ctx)
	r.pending, r.readError = len(items), err
	r.released++
}

func TestParentReleaseFollowsCommittedOutcomeAcknowledgement(t *testing.T) {
	queue := &acknowledgementQueue{SQLQueue: newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent"), ackError: errors.New("acknowledgement unavailable")}
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent",
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)
	completed, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete worker", err)
	if !completed {
		t.Fatal("worker completion lost its claim")
	}
	task, ok := queue.reads.Get(id)
	if !ok {
		t.Fatal("completed worker missing")
	}
	recorder := &acknowledgementRecorder{tasks: queue.reads}
	poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
	if err := poller.Outcomes.deliver(t.Context(), *task); !errors.Is(err, queue.ackError) {
		t.Fatalf("delivery error = %v, want acknowledgement failure", err)
	}
	if recorder.released != 0 {
		t.Fatal("parent released before acknowledgement committed")
	}
	queue.ackError = nil
	testutil.FailErr(t, "retry acknowledgement", poller.Outcomes.deliver(t.Context(), *task))
	testutil.FailErr(t, "read outcomes at release", recorder.readError)
	if recorder.released != 1 || recorder.pending != 0 {
		t.Fatalf("parent release: calls=%d pending outcomes=%d", recorder.released, recorder.pending)
	}
}

// A job can be answered between the list of outcomes and its delivery. It then
// has work left, so only a job that still waits for its answer is reported.
func TestHeldJobIsReportedOnlyWhileItWaitsForADecision(t *testing.T) {
	for reason, want := range map[workerstate.HoldReason]int{workerstate.HeldForDecision: 1, workerstate.HeldByPause: 0} {
		queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
		recorder := &cancellationOutcomeRecorder{}
		poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
		task := api.WorkerTask{
			ID: "job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", AgentType: "implementer", Prompt: "work", Brief: "work",
			ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusHeld, HoldReason: string(reason), Result: &api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)},
		}
		testdbseed.InsertSession(t, queue.store.db, "child", testdbseed.DefaultProjectID)
		task.ChildSessionID = "child"
		testutil.FailErr(t, "insert held job", queue.store.InsertTask(t.Context(), task))
		if reason == workerstate.HeldForDecision {
			testutil.FailErr(t, "ask", queue.store.queries.UpsertWorkerDecision(t.Context(), db.UpsertWorkerDecisionParams{
				ChildSessionID: "child", JobID: task.ID, DecisionJson: `{"question":"Continue?"}`, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), ID: "question",
			}))
		}
		testutil.FailErr(t, "deliver", poller.Outcomes.deliver(t.Context(), task))
		if len(recorder.results) != want {
			t.Errorf("held for %s: reported %d times, want %d", reason, len(recorder.results), want)
		}
	}
}

func TestSessionBridgeReleasesCycleOnlyAfterDeliveryAcknowledgement(t *testing.T) {
	for _, status := range api.WorkerStatusTerminalValues() {
		t.Run(string(status), func(t *testing.T) {
			sessions := &proofCountSessions{shouldNudge: true}
			bridge := &SessionOutcomeBridge{Workers: sessions, Loop: sessions, Results: sessions, State: sessions, Closure: sessions}
			var err error
			switch status {
			case api.WorkerStatusComplete:
				err = bridge.OnWorkerComplete(t.Context(), "job", api.WorkerResult{Status: "complete"})
			case api.WorkerStatusFailed:
				err = bridge.OnWorkerFailed(t.Context(), "job", errors.New("worker failed"))
			case api.WorkerStatusCanceled:
				err = bridge.OnWorkerComplete(t.Context(), "job", api.WorkerResult{Status: "canceled"})
			case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
			}
			testutil.FailErr(t, "project worker terminal", err)
			if sessions.terminalCalls.Load() != 0 {
				t.Fatal("projection released a cycle before delivery acknowledgement")
			}
			bridge.OnOutcomeDelivered(t.Context(), api.WorkerTask{ID: "job", ParentSessionID: "parent-1", Status: status})
			if sessions.terminalCalls.Load() != 1 {
				t.Fatal("delivery acknowledgement did not release the parent cycle")
			}
		})
	}
}

// storedCompletionShapes enumerates result_json values a settled job can hold:
// every settlement status, plus the shapes a build without the declared rule
// could leave behind.
func storedCompletionShapes() map[string]sql.NullString {
	shapes := map[string]sql.NullString{
		"null":         {},
		"empty":        {String: "", Valid: true},
		"no-status":    {String: `{"summary":"text","change_report":{"changed_paths":["kept.txt"]}}`, Valid: true},
		"blank-status": {String: `{"status":"","summary":"text"}`, Valid: true},
		"unrecognized": {String: `{"status":"unrecognized","summary":"text"}`, Valid: true},
	}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		shapes[string(status)] = sql.NullString{String: `{"status":"` + string(status) + `","summary":"text"}`, Valid: true}
	}
	return shapes
}

func TestPendingCompletionDeliversOnceUnderTheDeclaredRule(t *testing.T) {
	for name, stored := range storedCompletionShapes() {
		t.Run(name, func(t *testing.T) {
			queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
			now := time.Now().UTC().Format(time.RFC3339Nano)
			_, err := queue.store.db.ExecContext(t.Context(), `INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, result_json, created_at, completed_at) VALUES ('job', ?, 'parent', 'implementer', 'complete', 'work', 'work', ?, ?, ?)`,
				testdbseed.DefaultProjectID, stored, now, now)
			testutil.FailErr(t, "insert settled job", err)
			_, err = queue.store.db.ExecContext(t.Context(), `INSERT INTO worker_results(id, worker_job_id, status, result_json, created_at) VALUES ('res-job', 'job', 'complete', ?, ?)`,
				stored, now)
			testutil.FailErr(t, "insert worker result", err)
			recorder := &cancellationOutcomeRecorder{}
			poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
			for range 2 {
				testutil.FailErr(t, "deliver pending outcomes", poller.Outcomes.DeliverPending(t.Context()))
			}
			if len(recorder.results) != 1 {
				t.Fatalf("delivered %d times, want once", len(recorder.results))
			}
			got := recorder.results[0]
			var want api.WorkerResult
			if stored.Valid && stored.String != "" {
				testutil.FailErr(t, "decode stored result", json.Unmarshal([]byte(stored.String), &want))
			}
			if _, declared := want.DeclaredStatus(); declared {
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("declared result delivered as %+v, want %+v", got, want)
				}
				return
			}
			if got.Status != string(api.WorkerSummaryStatusFailed) || got.HintCode != WorkerResultStatusMissingCode || got.Summary != "" {
				t.Fatalf("undeclared result delivered as %+v", got)
			}
			if !reflect.DeepEqual(got.ChangeReport, want.ChangeReport) {
				t.Fatalf("change report %+v, want %+v", got.ChangeReport, want.ChangeReport)
			}
		})
	}
}

type flakyTaskReadStore struct {
	*TaskReads
	failReads atomic.Int32
	readErr   error
}

func (s *flakyTaskReadStore) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if s.failReads.Add(-1) >= 0 {
		return nil, false, s.readErr
	}
	return s.TaskReads.ReadTask(ctx, jobID)
}

type recordingSummaryProjection struct {
	workeroutcomes.SummaryProjection
	cards atomic.Int32
}

func (p *recordingSummaryProjection) Append(_ context.Context, _ string, in workeroutcomes.SummaryInput) (string, error) {
	p.cards.Add(1)
	return in.Status, nil
}

type recordingCancellationProjection struct {
	cards *atomic.Int32
}

func (p *recordingCancellationProjection) Append(context.Context, string, workeroutcomes.CancellationInput) error {
	p.cards.Add(1)
	return nil
}

type outcomeDeliveryProbe struct {
	results  *workeroutcomes.Results
	proofs   atomic.Int32
	wakes    atomic.Int32
	terminal atomic.Int32
}

func (p *outcomeDeliveryProbe) TaskByID(ctx context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	return p.results.TaskByID(ctx, jobID)
}

func (p *outcomeDeliveryProbe) ProjectResult(ctx context.Context, in workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return p.results.ProjectResult(ctx, in, result)
}

func (p *outcomeDeliveryProbe) ProjectFailure(ctx context.Context, in workeroutcomes.SummaryInput, err error) error {
	return p.results.ProjectFailure(ctx, in, err)
}

func (p *outcomeDeliveryProbe) RecordTerminalProof(context.Context, string, string, string) error {
	p.proofs.Add(1)
	return nil
}

func (p *outcomeDeliveryProbe) Terminal(context.Context, string, string) {
	p.terminal.Add(1)
}

func (p *outcomeDeliveryProbe) NudgeLegFinished(context.Context, string, time.Time, string, int, string, bool) {
}

func (p *outcomeDeliveryProbe) ShouldNudge(context.Context, string, string, string) bool {
	return true
}

func (p *outcomeDeliveryProbe) AfterTerminal(context.Context, string, string, anchor.Envelope) {
	p.wakes.Add(1)
}

func (p *outcomeDeliveryProbe) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

func (p *outcomeDeliveryProbe) Arm(context.Context, string, string) {}

func seedTerminalWorkerTask(t *testing.T, q *SQLQueue, status api.WorkerStatus) api.WorkerTask {
	t.Helper()
	ctx := t.Context()
	id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "check outcome delivery",
		Brief:           "fixture",
		ParentSessionID: "parent-1",
		AgentType:       "implementer",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker task", err)
	claimed, err := q.ClaimNext(ctx, ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker task", err)
	switch status {
	case api.WorkerStatusComplete:
		won, completeErr := q.Complete(ctx, claimed, api.WorkerResult{
			Status:   string(api.WorkerSummaryStatusComplete),
			Response: "done",
		})
		if completeErr != nil || !won {
			t.Fatalf("complete won=%v err=%v", won, completeErr)
		}
	case api.WorkerStatusFailed:
		won, failErr := q.Fail(ctx, claimed, errors.New("worker execution failed"))
		if failErr != nil || !won {
			t.Fatalf("fail won=%v err=%v", won, failErr)
		}
	case api.WorkerStatusCanceled:
		if cancelErr := q.Cancel(ctx, id, &api.WorkerResult{
			Status:   string(api.WorkerSummaryStatusCanceled),
			Response: "stopped by operator",
		}); cancelErr != nil {
			t.Fatalf("cancel err=%v", cancelErr)
		}
	default:
		t.Fatalf("unsupported status %q", status)
	}
	pending, err := q.reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "list pending outcomes", err)
	for _, task := range pending {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("seeded task %s not found in pending outcomes", id)
	return api.WorkerTask{}
}

func TestDeliverOutcomeRetriesTransientTaskReadErrorOnce(t *testing.T) {
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusComplete,
		api.WorkerStatusFailed,
		api.WorkerStatusCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
			task := seedTerminalWorkerTask(t, q, status)

			readErr := errors.New("transient sqlite busy")
			flaky := &flakyTaskReadStore{TaskReads: q.reads, readErr: readErr}
			flaky.failReads.Store(1)

			summaries := &recordingSummaryProjection{}
			cancellations := &recordingCancellationProjection{cards: &summaries.cards}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
				Tasks:         flaky,
				Summaries:     summaries,
				Cancellations: cancellations,
			})
			probe := &outcomeDeliveryProbe{results: results}
			bridge := &SessionOutcomeBridge{
				Workers: probe,
				Loop:    probe,
				Results: probe,
				State:   probe,
				Closure: probe,
			}
			delivery := NewOutcomeDelivery(q, q.reads, bridge)

			// First attempt fails on task read: no card, no proof, no wake, outcome stays pending.
			err := delivery.deliver(ctx, task)
			if !errors.Is(err, readErr) {
				t.Fatalf("first deliverOutcome err = %v, want %v", err, readErr)
			}
			if summaries.cards.Load() != 0 || probe.proofs.Load() != 0 || probe.wakes.Load() != 0 {
				t.Fatalf("failed read produced side effects: cards=%d proofs=%d wakes=%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load())
			}
			pending, err := q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "list pending after failed read", err)
			if len(pending) != 1 || pending[0].ID != task.ID {
				t.Fatalf("pending outcomes after failed read = %+v, want [%s]", pending, task.ID)
			}

			// Second attempt succeeds: one card, one proof, expected wake count, and outcome acknowledged.
			if err := delivery.deliver(ctx, task); err != nil {
				t.Fatalf("second deliverOutcome err = %v", err)
			}
			wantWakes := int32(1)
			if status == api.WorkerStatusCanceled {
				wantWakes = 0
			}
			if summaries.cards.Load() != 1 || probe.proofs.Load() != 1 || probe.wakes.Load() != wantWakes {
				t.Fatalf("after recovery got cards=%d proofs=%d wakes=%d, want 1/1/%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load(), wantWakes)
			}
			pending, err = q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "list pending after recovery", err)
			if len(pending) != 0 {
				t.Fatalf("pending outcomes after recovery = %+v, want empty", pending)
			}
		})
	}
}

type midBatchDecisionAnswerRecorder struct {
	completed  []string
	onFirst    func()
	firstFired bool
}

func (r *midBatchDecisionAnswerRecorder) OnWorkerComplete(_ context.Context, jobID string, _ api.WorkerResult) error {
	r.completed = append(r.completed, jobID)
	if !r.firstFired && r.onFirst != nil {
		r.firstFired = true
		r.onFirst()
	}
	return nil
}

func (*midBatchDecisionAnswerRecorder) OnWorkerFailed(context.Context, string, error) error {
	return nil
}

func (*midBatchDecisionAnswerRecorder) OnOutcomeDelivered(context.Context, api.WorkerTask) {}

func TestDeliverPendingOutcomesSkipsQuestionAnsweredMidBatch(t *testing.T) {
	ctx := t.Context()
	q := newTestQueue(t, 2, testdbseed.DefaultProjectID, "parent-1")
	testdbseed.InsertChildSession(t, q.store.db, "child-1", "parent-1")
	first := seedTerminalWorkerTask(t, q, api.WorkerStatusComplete)

	decisionID, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "needs decision",
		Brief:           "needs decision",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue decision worker", err)
	claimed, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim decision worker", err)
	if claimed.ID != decisionID {
		t.Fatalf("claimed %q, want %q", claimed.ID, decisionID)
	}
	testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, decisionID, "child-1"))
	testdbseed.InsertWorkerRound(t, q.store.db, decisionID)
	_, err = sessiondecisions.NewSQL(q.store.db).Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: decisionID, Question: "Which format?",
	})
	testutil.FailErr(t, "put decision", err)
	won, err := q.Complete(ctx, claimed, api.WorkerResult{
		Status:  string(api.WorkerSummaryStatusNeedsDecision),
		Summary: "question pending",
	})
	testutil.FailErr(t, "hold worker for decision", err)
	if !won {
		t.Fatal("needs_decision completion did not commit")
	}

	recorder := &midBatchDecisionAnswerRecorder{}
	recorder.onFirst = func() {
		// Answer the held decision mid-batch so the second task resumes to pending.
		_, err := q.store.db.ExecContext(ctx,
			`UPDATE worker_jobs SET status = ?, hold_reason = '' WHERE id = ?`,
			string(api.WorkerStatusPending), decisionID)
		testutil.FailErr(t, "resume answered decision job mid-batch", err)
	}
	testutil.FailErr(t, "deliver pending outcomes", NewOutcomeDelivery(q, q.reads, recorder).DeliverPending(ctx))

	if len(recorder.completed) != 1 || recorder.completed[0] != first.ID {
		t.Fatalf("delivered outcomes = %v, want only [%s] (answered question must not deliver)", recorder.completed, first.ID)
	}
	var deliveries int
	testutil.FailErr(t, "count deliveries of the resumed task",
		q.store.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM worker_results WHERE worker_job_id = ?1 AND COALESCE(delivered_at, '') != '')
			+ (SELECT COUNT(*) FROM worker_decisions WHERE job_id = ?1 AND COALESCE(delivered_at, '') != '')`, decisionID).Scan(&deliveries))
	if deliveries != 0 {
		t.Fatal("the resumed task was marked as delivered")
	}
}

func TestDeliverOutcomeAbsentJobPreservesExistingBehavior(t *testing.T) {
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusComplete,
		api.WorkerStatusFailed,
		api.WorkerStatusCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
			const absentJobID = "job-does-not-exist"

			summaries := &recordingSummaryProjection{}
			cancellations := &recordingCancellationProjection{cards: &summaries.cards}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
				Tasks:         q.reads,
				Summaries:     summaries,
				Cancellations: cancellations,
			})
			probe := &outcomeDeliveryProbe{results: results}
			bridge := &SessionOutcomeBridge{
				Workers: probe,
				Loop:    probe,
				Results: probe,
				State:   probe,
				Closure: probe,
			}

			var err error
			switch status {
			case api.WorkerStatusComplete:
				err = bridge.OnWorkerComplete(ctx, absentJobID, api.WorkerResult{
					Status:   string(api.WorkerSummaryStatusComplete),
					Response: "done",
				})
			case api.WorkerStatusFailed:
				err = bridge.OnWorkerFailed(ctx, absentJobID, errors.New("worker execution failed"))
			case api.WorkerStatusCanceled:
				err = bridge.OnWorkerComplete(ctx, absentJobID, api.WorkerResult{
					Status:   string(api.WorkerSummaryStatusCanceled),
					Response: "canceled",
				})
			default:
				t.Fatalf("no bridge delivery for status %s", status)
			}
			if err != nil {
				t.Fatalf("absent job bridge delivery err = %v, want nil", err)
			}
			if summaries.cards.Load() != 0 || probe.proofs.Load() != 0 || probe.wakes.Load() != 0 {
				t.Fatalf("absent job produced side effects: cards=%d proofs=%d wakes=%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load())
			}
		})
	}
}

type holdingDecisionRecorder struct {
	onComplete   func(ctx context.Context, jobID string, result api.WorkerResult) error
	deliveredCnt atomic.Int32
}

func (r *holdingDecisionRecorder) OnWorkerComplete(ctx context.Context, jobID string, result api.WorkerResult) error {
	if r.onComplete != nil {
		return r.onComplete(ctx, jobID, result)
	}
	return nil
}

func (r *holdingDecisionRecorder) OnWorkerFailed(context.Context, string, error) error { return nil }

func (r *holdingDecisionRecorder) OnOutcomeDelivered(context.Context, api.WorkerTask) {
	r.deliveredCnt.Add(1)
}

// TestN445DecisionReplacementClearsReceiptAndSkipsStaleAck verifies that
// replacing a decision (even with identical words) gives it a fresh ID and
// undelivered receipt, and that a stale in-flight delivery finishing after
// replacement is a no-op that does not call OnOutcomeDelivered or ack the new
// decision.
func TestN445DecisionReplacementClearsReceiptAndSkipsStaleAck(t *testing.T) {
	ctx := t.Context()
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-n445")
	testdbseed.InsertSession(t, queue.store.db, "child-n445", testdbseed.DefaultProjectID)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := queue.store.db.ExecContext(ctx, `INSERT INTO worker_jobs(id, project_id, parent_session_id, child_session_id, agent_type, status, hold_reason, prompt, brief, result_json, created_at)
		VALUES ('job-n445', ?, 'parent-n445', 'child-n445', 'implementer', 'held', 'decision', 'work', 'work', '{"status":"needs_decision"}', ?)`,
		testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert decision-held job", err)

	q := db.New(queue.store.db)
	const sameWords = `{"question":"Proceed with option A?","options":["yes","no"]}`
	testutil.FailErr(t, "upsert first decision", q.UpsertWorkerDecision(ctx, db.UpsertWorkerDecisionParams{
		ChildSessionID: "child-n445", JobID: "job-n445", DecisionJson: sameWords, CreatedAt: now, ID: "dec-1",
	}))

	replaced := false
	rec := &holdingDecisionRecorder{
		onComplete: func(ctx context.Context, _ string, _ api.WorkerResult) error {
			if !replaced {
				replaced = true
				// Simulate answering and asking a second question with identical words
				// before the first delivery acknowledges.
				testutil.FailErr(t, "upsert second identical decision", q.UpsertWorkerDecision(ctx, db.UpsertWorkerDecisionParams{
					ChildSessionID: "child-n445", JobID: "job-n445", DecisionJson: sameWords, CreatedAt: now, ID: "dec-2",
				}))
			}
			return nil
		},
	}

	delivery := NewOutcomeDelivery(queue, queue.reads, rec)
	testutil.FailErr(t, "first deliver (stale ack)", delivery.DeliverPending(ctx))
	if rec.deliveredCnt.Load() != 0 {
		t.Fatalf("stale ack called OnOutcomeDelivered %d times, want 0", rec.deliveredCnt.Load())
	}

	// Second question must still be pending and deliver cleanly on the next pass.
	pending, err := queue.reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "list pending after replacement", err)
	if len(pending) != 1 || pending[0].ID != "job-n445" {
		t.Fatalf("pending after replacement = %+v, want [job-n445]", pending)
	}
	testutil.FailErr(t, "second deliver (fresh decision)", delivery.DeliverPending(ctx))
	if rec.deliveredCnt.Load() != 1 {
		t.Fatalf("fresh decision OnOutcomeDelivered = %d, want 1", rec.deliveredCnt.Load())
	}
	pending, err = queue.reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "list pending after fresh ack", err)
	if len(pending) != 0 {
		t.Fatalf("pending after fresh ack = %+v, want empty", pending)
	}
}
