package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
			if err := poller.deliverOutcome(t.Context(), task.ID); !errors.Is(err, queue.ackError) {
				t.Fatalf("delivery error=%v", err)
			}
			queue.ackError = nil
			testutil.FailErr(t, "retry canceled outcome", poller.deliverOutcome(t.Context(), task.ID))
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

func (q *acknowledgementQueue) MarkOutcomeDelivered(ctx context.Context, id string) error {
	if q.ackError != nil {
		return q.ackError
	}
	return q.SQLQueue.MarkOutcomeDelivered(ctx, id)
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
	recorder := &acknowledgementRecorder{tasks: queue.reads}
	poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
	if err := poller.deliverOutcome(t.Context(), id); !errors.Is(err, queue.ackError) {
		t.Fatalf("delivery error = %v, want acknowledgement failure", err)
	}
	if recorder.released != 0 {
		t.Fatal("parent released before acknowledgement committed")
	}
	queue.ackError = nil
	testutil.FailErr(t, "retry acknowledgement", poller.deliverOutcome(t.Context(), id))
	testutil.FailErr(t, "read outcomes at release", recorder.readError)
	if recorder.released != 1 || recorder.pending != 0 {
		t.Fatalf("parent release: calls=%d pending outcomes=%d", recorder.released, recorder.pending)
	}
}

// A job can be answered between the list of outcomes and its delivery. It then
// has work left, so only a job that still waits for its answer is reported.
func TestHeldJobIsReportedOnlyWhileItWaitsForADecision(t *testing.T) {
	for reason, want := range map[workerstate.HoldReason]int{workerstate.HeldForDecision: 1, workerstate.HeldForRound: 0, workerstate.HeldByPause: 0} {
		queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
		recorder := &cancellationOutcomeRecorder{}
		poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
		task := api.WorkerTask{
			ID: "job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", AgentType: "implementer", Prompt: "work", Brief: "work",
			ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusHeld, HoldReason: string(reason), Result: &api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)},
		}
		testutil.FailErr(t, "insert held job", queue.store.InsertTask(t.Context(), task))
		testutil.FailErr(t, "deliver", poller.deliverOutcome(t.Context(), task.ID))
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
			_, err := queue.store.db.ExecContext(t.Context(), `INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, result_json, created_at, completed_at) VALUES ('job', ?, 'parent', 'implementer', 'complete', 'work', 'work', ?, ?, ?)`,
				testdbseed.DefaultProjectID, stored, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
			testutil.FailErr(t, "insert settled job", err)
			recorder := &cancellationOutcomeRecorder{}
			poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
			for range 2 {
				testutil.FailErr(t, "deliver pending outcomes", poller.deliverPendingOutcomes(t.Context()))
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

type listingHookTasks struct {
	WorkerTasks
	afterList func()
}

func (l *listingHookTasks) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	items, err := l.WorkerTasks.ListPendingOutcomes(ctx)
	if err == nil && l.afterList != nil {
		fn := l.afterList
		l.afterList = nil
		fn()
	}
	return items, err
}

func TestDeliverPendingOutcomesSkipsAlreadyAcknowledgedJob(t *testing.T) {
	ctx := t.Context()
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	testutil.FailErr(t, "complete worker", err)
	if !won {
		t.Fatal("worker completion lost its claim")
	}

	sessions := &proofCountSessions{shouldNudge: true}
	inner := &outcomeCountRecorder{}
	bridge := &SessionOutcomeBridge{Workers: sessions, Loop: sessions, Results: sessions, State: sessions, Closure: sessions, Inner: inner}
	otherPoller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), bridge)
	hooked := &listingHookTasks{
		WorkerTasks: queue.reads,
		afterList: func() {
			otherPoller.publishCommittedOutcome(ctx, id)
		},
	}
	poller := NewLocalWorkerPoller(queue, hooked, panicExecutor{}, DefaultWorkersConfig(), bridge)
	testutil.FailErr(t, "deliver pending outcomes", poller.deliverPendingOutcomes(ctx))
	if got := inner.completeCalls.Load(); got != 1 {
		t.Fatalf("complete deliveries = %d, want 1", got)
	}
	if len(sessions.armedJobs) != 1 {
		t.Fatalf("ProgressClosure.Arm calls = %v, want 1", sessions.armedJobs)
	}
}

func TestDeliverPendingOutcomesSkipsStaleRoundAfterNewRoundStarts(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	messages := sessionstore.NewSQL(database)
	outbox := eventoutbox.New(database, nil)
	messages.SetEventOutbox(outbox, &events.Publisher{})
	queue := NewSQLServices(database, 1).Queue
	queue.SetEventOutbox(outbox)

	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		ParentSessionID: "parent-1", ChildSessionID: "child-1", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 1", err)
	testutil.FailErr(t, "set child session", queue.SetChildSessionID(ctx, id, "child-1"))
	decisions := sessiondecisions.NewSQL(database)
	testutil.FailErr(t, "put decision", decisions.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: id, Question: "Proceed?", Options: []string{"Yes", "No"},
	}))
	decision, ok, err := decisions.Get(ctx, "child-1")
	testutil.FailErr(t, "get decision", err)
	if !ok {
		t.Fatal("decision missing after put")
	}
	won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)})
	testutil.FailErr(t, "complete round 1 with decision", err)
	if !won {
		t.Fatal("round 1 completion lost its claim")
	}

	sessions := &proofCountSessions{shouldNudge: true}
	inner := &outcomeCountRecorder{}
	bridge := &SessionOutcomeBridge{Workers: sessions, Loop: sessions, Results: sessions, State: sessions, Closure: sessions, Inner: inner}
	otherPoller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), bridge)
	resolver := NewSQLDecisionResolver(messages, queue)

	var hookErr error
	hooked := &listingHookTasks{
		WorkerTasks: queue.reads,
		afterList: func() {
			otherPoller.publishCommittedOutcome(ctx, id)
			if err := resolver.Resolve(ctx, decision, api.Message{Role: api.MessageRoleUser, Content: "Decision: Yes"}); err != nil {
				hookErr = err
				return
			}
			if _, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}); err != nil {
				hookErr = err
			}
		},
	}
	poller := NewLocalWorkerPoller(queue, hooked, panicExecutor{}, DefaultWorkersConfig(), bridge)
	testutil.FailErr(t, "deliver pending outcomes", poller.deliverPendingOutcomes(ctx))
	testutil.FailErr(t, "start round 2 after list", hookErr)
	if got := inner.completeCalls.Load(); got != 1 {
		t.Fatalf("complete deliveries = %d, want 1", got)
	}
	if len(sessions.armedJobs) != 0 {
		t.Fatalf("ProgressClosure.Arm calls = %v, want none", sessions.armedJobs)
	}
	var delivered int
	testutil.FailErr(t, "count outcome deliveries", database.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_outcome_deliveries WHERE worker_job_id = ?`, id).Scan(&delivered))
	if delivered != 0 {
		t.Fatalf("worker_outcome_deliveries rows = %d, want 0 for active new round", delivered)
	}
}

type failingPendingOutcomeTasks struct {
	WorkerTasks
	readErr error
}

func (f *failingPendingOutcomeTasks) ReadPendingOutcome(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, f.readErr
}

func TestDeliverOutcomeReturnsErrorOnFailedPendingRead(t *testing.T) {
	ctx := t.Context()
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	testutil.FailErr(t, "complete worker", err)
	if !won {
		t.Fatal("worker completion lost its claim")
	}

	readErr := errors.New("pending outcome read failed")
	recorder := &cancellationOutcomeRecorder{}
	poller := NewLocalWorkerPoller(queue, &failingPendingOutcomeTasks{WorkerTasks: queue.reads, readErr: readErr}, panicExecutor{}, DefaultWorkersConfig(), recorder)
	if err := poller.deliverOutcome(ctx, id); !errors.Is(err, readErr) {
		t.Fatalf("deliverOutcome error = %v, want %v", err, readErr)
	}
	if len(recorder.results) != 0 {
		t.Fatalf("deliveries = %d, want 0 after failed read", len(recorder.results))
	}
}
