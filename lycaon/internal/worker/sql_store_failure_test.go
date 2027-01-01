package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLStoreFailureJSONRoundtrip(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	store := NewSQLStore(sqlDB)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	task := api.WorkerTask{
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "code-reviewer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
		Status:          api.WorkerStatusPending,
	}
	testutil.FailErr(t, "store.InsertTask", store.InsertTask(context.Background(), task))

	claimed, err := store.ClaimNext(context.Background(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	}, 0, nil)
	testutil.FailErr(t, "store.ClaimNext", err)
	jobID := claimed.ID

	failure := &api.WorkerFailure{
		Code:            "worker_closeout_exhausted",
		Title:           "Worker could not finish",
		Message:         "The worker used every tool turn and both closing attempts.",
		SuggestedAction: "Retry with a narrower task() brief.",
	}
	stale := *claimed
	stale.ClaimToken = "stale"
	won, _, err := store.FailJob(context.Background(), &stale, "stale failure", failure, keptChanges{}, "")
	testutil.FailErr(t, "store.FailJob stale", err)
	if won {
		t.Fatal("stale claim failed the worker")
	}
	won, _, err = store.FailJob(
		context.Background(),
		claimed,
		"llm turn timed out: context deadline exceeded",
		failure,
		keptChanges{},
		"",
	)
	testutil.FailErr(t, "store.FailJob", err)
	if !won {
		t.Fatal("FailJob lost the terminal CAS")
	}

	got, ok := store.getTask(context.Background(), jobID)
	if !ok {
		t.Fatal("getTask missing job")
	}
	if got.Status != api.WorkerStatusFailed {
		t.Fatalf("status = %q want failed", got.Status)
	}
	if got.Failure == nil {
		t.Fatal("Failure nil after reload")
	}
	if got.Failure.Code != failure.Code || got.Failure.Message != failure.Message {
		t.Fatalf("Failure = %+v want %+v", got.Failure, failure)
	}
}

// A start that stops between storing a worker's chat and binding it leaves the chat to its job,
// however the job then ends.
func TestEndedJobTakesTheChatOfItsInterruptedStart(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *SQLQueue, *api.WorkerTask){
		"complete": func(t *testing.T, q *SQLQueue, task *api.WorkerTask) {
			won, err := q.Complete(t.Context(), task, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete), Summary: "done"})
			if err != nil || !won {
				t.Fatalf("complete = %v, %v", won, err)
			}
		},
		"failed": func(t *testing.T, q *SQLQueue, task *api.WorkerTask) {
			won, _, err := q.store.FailJob(t.Context(), task, "the host stopped", nil, keptChanges{}, "")
			if err != nil || !won {
				t.Fatalf("fail = %v, %v", won, err)
			}
		},
		"stopped": func(t *testing.T, q *SQLQueue, task *api.WorkerTask) {
			won, err := q.store.CancelJob(t.Context(), task.ID, nil, keptChanges{})
			if err != nil || !won {
				t.Fatalf("cancel = %v, %v", won, err)
			}
		},
	} {
		for _, stored := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, chat stored %v", name, stored), func(t *testing.T) {
				repos := storetest.New(t, testdbseed.DefaultProjectID)
				parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create parent", err)
				q := NewSQLServices(repos.DB(), 1).Queue
				id, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{Prompt: "review", Brief: "review", ParentSessionID: parent.ID, AgentType: "reviewer", ExecutionTarget: api.ExecutionTargetLocal})
				testutil.FailErr(t, "enqueue", err)
				testdbseed.InsertWorkerRound(t, repos.DB(), id)
				claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
				testutil.FailErr(t, "claim", err)
				var want string
				if stored {
					chat, err := repos.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{WorkerJobID: id, AgentType: "reviewer", Prompt: "review"})
					testutil.FailErr(t, "store chat", err)
					want = chat.ID
				}
				end(t, q, claimed)
				var job, worker string
				testutil.FailErr(t, "read chat of the job and its worker", repos.DB().QueryRowContext(t.Context(), `
					SELECT COALESCE(j.child_session_id, ''), COALESCE(w.child_session_id, '')
					FROM worker_jobs j JOIN worker_rounds r ON r.job_id = j.id JOIN workers w ON w.id = r.worker_id
					WHERE j.id = ?`, id).Scan(&job, &worker))
				if job != want || worker != want {
					t.Fatalf("job has chat %q, its worker %q, want %q", job, worker, want)
				}
			})
		}
	}
}

// A job holds its paths as long as its changes can land, and no longer.
func TestEndedJobHoldsPathsOnlyForChangesThatCanLand(t *testing.T) {
	inWorkspace := keptChanges{unsaved: errors.New("no checkpoint"), held: true, inWorkspace: "shared"}
	stopped := func(kept keptChanges) *api.WorkerResult {
		return &api.WorkerResult{Status: string(api.WorkerStatusCanceled), ChangeReport: kept.applyStorageLocations(nil)}
	}
	for name, tc := range map[string]struct {
		kept keptChanges
		want int
	}{
		"nothing kept":             {keptChanges{}, 0},
		"a result waits":           {keptChanges{checkpointID: "chk"}, 1},
		"its folder holds changes": {inWorkspace, 1},
	} {
		for _, end := range []string{"failed", "stopped"} {
			t.Run(name+", "+end, func(t *testing.T) {
				q := cancellationQueue(t)
				id := enqueueCancellationWorker(t, q)
				seedWorkerReservation(t, q.store, id, "chat")
				claimed := claimCancellationWorker(t, q)
				var won bool
				var err error
				if end == "failed" {
					won, _, err = q.store.FailJob(t.Context(), claimed, "the host stopped", nil, tc.kept, "")
				} else {
					won, err = q.store.CancelJob(t.Context(), id, stopped(tc.kept), tc.kept)
				}
				if err != nil || !won {
					t.Fatalf("end = %v, %v", won, err)
				}
				assertReservationCount(t, q.store, "chat", tc.want)
			})
		}
	}
	t.Run("complete without changes", func(t *testing.T) {
		q := cancellationQueue(t)
		id := enqueueCancellationWorker(t, q)
		seedWorkerReservation(t, q.store, id, "chat")
		claimed := claimCancellationWorker(t, q)
		if _, err := q.store.CompleteJob(t.Context(), deliveryPending, id, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}, claimed.ClaimToken, api.WorkerMergeStatusAborted, "", "", ""); err != nil {
			testutil.FailErr(t, "q.store.CompleteJob failed", err)
		}
		assertReservationCount(t, q.store, "chat", 0)
	})
	t.Run("a later round saves the folder", func(t *testing.T) {
		q := cancellationQueue(t)
		id := enqueueCancellationWorker(t, q)
		seedWorkerReservation(t, q.store, id, "chat")
		claimCancellationWorker(t, q)
		won, err := q.store.CancelJob(t.Context(), id, stopped(inWorkspace), inWorkspace)
		if err != nil || !won {
			t.Fatalf("cancel = %v, %v", won, err)
		}
		testutil.FailErr(t, "save folder", q.store.inTx(t.Context(), func(_ *db.Queries, tx *sql.Tx) error {
			return q.store.saveWorkspaceChangesTx(t.Context(), tx, "later-round", "/folders/shared")
		}))
		var holder string
		testutil.FailErr(t, "read holder", q.store.db.QueryRowContext(t.Context(), "SELECT agent FROM call_reservations").Scan(&holder))
		if holder != "later-round" {
			t.Fatalf("held by %q, want the round that saved the changes", holder)
		}
		assertReservationCount(t, q.store, "chat", 1)
	})
}

func TestTerminalWorkerFailureRetainsCommittedFindings(t *testing.T) {
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create live parent", err)
	q := NewSQLServices(repos.DB(), 1).Queue
	id, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{Prompt: "review", Brief: "fixture", ParentSessionID: parent.ID, AgentType: "reviewer", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	store := findings.NewSQLStore(q.store.db)
	handler := reporting.FindingsHandler(reporting.RecordFindingGates{}, store)
	child, err := repos.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{WorkerJobID: id, AgentType: "reviewer", Prompt: "review"})
	testutil.FailErr(t, "create real worker child", err)
	testutil.FailErr(t, "bind worker to child", q.SetChildSessionID(t.Context(), id, child.ID))
	var providerCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			providerCalls.Add(1)
		}
		http.Error(w, "fixture unavailable", http.StatusBadRequest)
	}))
	defer provider.Close()
	driver := openaicompat.New("fixture", provider.URL, "", []modelinfo.Entry{{ID: "model"}})
	claim := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}
	for i := 0; i < 2; i++ {
		task, err := q.ClaimNext(t.Context(), claim)
		if err != nil || task == nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		if i == 0 {
			testutil.FailErr(t, "persist authorized child-local observation", repos.Transcript.AppendMessages(t.Context(), child.ID, api.Message{Role: api.MessageRoleUser, WorkerID: id, Content: "review"}, api.Message{Role: api.MessageRoleTool, WorkerID: id, Content: "child-local fixture", ToolResult: &api.ToolResult{Tool: "read_file", Outcome: api.ToolResultOutcomeCompleted, Content: "child-local fixture"}}))
		} else {
			if task.ChildSessionID != child.ID {
				t.Fatal("retry changed child")
			}
			history, err := repos.Transcript.GetWorkerJobMessages(t.Context(), child.ID, id)
			testutil.FailErr(t, "reload prior job history", err)
			if len(history) < 2 || history[len(history)-1].Content != "child-local fixture" {
				t.Fatal("attempt history missing")
			}
		}
		for _, note := range []string{"first committed observation", "second committed observation"} {
			_, err := handler(t.Context(), map[string]any{"summary": note, "ref": "fixture.go:2"}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: child.ID, RootSessionID: parent.ID, WorkerJobID: id}})
			testutil.FailErr(t, "commit finding", err)
		}
		before := providerCalls.Load()
		_, providerErr := driver.Complete(t.Context(), modelcall.CompletionRequest{Model: "model"})
		if providerErr == nil || providerCalls.Load() <= before {
			t.Fatal("provider failure absent")
		}
		var won bool
		if i == 0 {
			won, err = q.Retry(t.Context(), task, providerErr)
		} else {
			won, err = q.Fail(t.Context(), task, providerErr)
		}
		if err != nil || !won {
			t.Fatalf("attempt %d settlement won=%v err=%v", i, won, err)
		}
	}
	rows, err := store.List(t.Context(), parent.ID, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("retained finding count=%d err=%v", len(rows), err)
	}
	var result string
	testutil.FailErr(t, "read immutable result", q.store.db.QueryRowContext(t.Context(), "SELECT COALESCE(result_json,'') FROM worker_results WHERE worker_job_id=?", id).Scan(&result))
	if !strings.Contains(result, "first committed observation") || !strings.Contains(result, "incomplete") {
		t.Fatalf("two owned findings survived, terminal result=%q", result)
	}

	t.Logf("two failed worker attempts, %d HTTP writes", providerCalls.Load())
	if strings.Contains(result, "child-local fixture") {
		t.Fatalf("provider calls=%d, or private output copied into result", providerCalls.Load())
	}
	projection := &partialSummarySink{}
	outcomes := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: q.reads, Summaries: projection})
	in, ok, err := outcomes.TaskByID(t.Context(), id)
	if err != nil || !ok {
		t.Fatalf("missing failed task: ok=%v err=%v", ok, err)
	}
	testutil.FailErr(t, "project failed result", outcomes.ProjectFailure(t.Context(), in, errors.New("fixture provider unavailable")))
	if projection.last.Status != "failed" || !strings.Contains(projection.last.Report.Brief, "second committed observation") {
		t.Fatalf("parent projection lost partial results: %+v", projection.last.Report)
	}
	testutil.FailErr(t, "delete live parent", repos.Sessions.Delete(t.Context(), parent.ID))
	for _, table := range []string{"worker_results WHERE result_json IS NOT NULL", "worker_jobs WHERE result_json IS NOT NULL", "findings", "messages"} {
		var count int
		testutil.FailErr(t, "verify deleted owner "+table, repos.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
		if count != 0 {
			t.Fatalf("deleted owner left %d rows in %s", count, table)
		}
	}
}

type partialSummarySink struct {
	workeroutcomes.SummaryProjection
	last workeroutcomes.SummaryInput
}

func (s *partialSummarySink) Append(_ context.Context, _ string, in workeroutcomes.SummaryInput) (string, error) {
	s.last = in
	return in.Status, nil
}

func TestFailedWorkerBeforeAnyFindingReportsIncompleteCoverage(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	id, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{Prompt: "review", Brief: "fixture", ParentSessionID: "parent", AgentType: "reviewer", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	task, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	won, err := q.Fail(t.Context(), task, errors.New("provider unavailable"))
	if !won || err != nil {
		t.Fatalf("fail=%v %v", won, err)
	}
	settled, ok := q.reads.Get(id)
	if !ok || settled.Result == nil || settled.Result.CompletionReport == nil || settled.Result.CompletionReport.LegStatus != "blocked" || len(settled.Result.CompletionReport.Findings) != 0 || !strings.Contains(settled.Result.Summary, "incomplete") {
		t.Fatal("missing explicit empty partial result")
	}
}
