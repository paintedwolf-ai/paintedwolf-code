package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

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
	for reason, want := range map[workerstate.HoldReason]int{workerstate.HeldForDecision: 1, workerstate.HeldForRound: 0, workerstate.HeldByPause: 0} {
		queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
		recorder := &cancellationOutcomeRecorder{}
		poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
		task := api.WorkerTask{
			ID: "job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", AgentType: "implementer", Prompt: "work", Brief: "work",
			ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusHeld, HoldReason: string(reason), Result: &api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)},
		}
		testutil.FailErr(t, "insert held job", queue.store.InsertTask(t.Context(), task))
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
			_, err := queue.store.db.ExecContext(t.Context(), `INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, result_json, created_at, completed_at) VALUES ('job', ?, 'parent', 'implementer', 'complete', 'work', 'work', ?, ?, ?)`,
				testdbseed.DefaultProjectID, stored, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
			testutil.FailErr(t, "insert settled job", err)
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
