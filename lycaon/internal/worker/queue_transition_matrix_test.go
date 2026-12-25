package worker_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func newMatrixQueue(t *testing.T) (*db.Store, *worker.SQLQueue, *worker.TaskReads) {
	t.Helper()
	database := testdbfixture.Open(t, "matrix.db")
	testdbseed.InsertSessionWithRoot(t, database, "parent-1", testdbseed.DefaultProjectID, t.TempDir())
	services := worker.NewSQLServices(database, 1)
	return database, services.Queue, services.Tasks
}

var matrixClaim = worker.ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal}

// queueStatusTransition invokes one WorkerQueue method against the seeded job.
type queueStatusTransition func(ctx context.Context, q worker.WorkerQueue, jobID string, task *api.WorkerTask) (bool, error)

var queueStatusTransitions = map[string]queueStatusTransition{
	"ClaimNext": func(ctx context.Context, q worker.WorkerQueue, _ string, _ *api.WorkerTask) (bool, error) {
		claimed, err := q.ClaimNext(ctx, matrixClaim)
		return claimed != nil, err
	},
	"Complete": func(ctx context.Context, q worker.WorkerQueue, _ string, task *api.WorkerTask) (bool, error) {
		return q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	},
	"Retry": func(ctx context.Context, q worker.WorkerQueue, _ string, task *api.WorkerTask) (bool, error) {
		return q.Retry(ctx, task, errors.New("retry error"))
	},
	"Park": func(ctx context.Context, q worker.WorkerQueue, _ string, task *api.WorkerTask) (bool, error) {
		return q.Park(ctx, task)
	},
	"ResumeReadyWaits": func(ctx context.Context, q worker.WorkerQueue, _ string, _ *api.WorkerTask) (bool, error) {
		n, err := q.ResumeReadyWaits(ctx)
		return n > 0, err
	},
	"Fail": func(ctx context.Context, q worker.WorkerQueue, _ string, task *api.WorkerTask) (bool, error) {
		return q.Fail(ctx, task, errors.New("fail error"))
	},
	"RequestCancellation": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return q.RequestCancellation(ctx, jobID)
	},
	"RequestClaimCancellation": func(ctx context.Context, q worker.WorkerQueue, _ string, task *api.WorkerTask) (bool, error) {
		return q.RequestClaimCancellation(ctx, task)
	},
	"StopExecution": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return false, q.StopExecution(ctx, jobID)
	},
	"Cancel": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return false, q.Cancel(ctx, jobID, &api.WorkerResult{Status: "canceled"})
	},
	"CancelTransition": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return q.CancelTransition(ctx, jobID, &api.WorkerResult{Status: "canceled"})
	},
	"FinishCanceled": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return false, q.FinishCanceled(ctx, jobID, &api.WorkerResult{Status: "canceled"})
	},
	"Hold": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return false, q.Hold(ctx, jobID)
	},
	"ReleaseAdmitted": func(ctx context.Context, q worker.WorkerQueue, jobID string, _ *api.WorkerTask) (bool, error) {
		return false, q.ReleaseAdmitted(ctx, jobID)
	},
	"RecoverExpiredClaims": func(ctx context.Context, q worker.WorkerQueue, _ string, _ *api.WorkerTask) (bool, error) {
		recovered, err := q.RecoverExpiredClaims(ctx)
		return len(recovered) > 0, err
	},
}

var queueMethodsWithoutStatusWrites = map[string]string{
	"WithTaskAdmission":     "admission gate around a caller's transition",
	"Enqueue":               "creates a new job",
	"PrepareEnqueue":        "fills fields before a job exists",
	"PublishEnqueued":       "publishes an event for an existing row",
	"SetChildSessionID":     "binds the child session only",
	"PublishWorkerProgress": "progress snapshot only",
	"RenewClaim":            "extends a running lease only",
	"MarkOutcomeDelivered":  "delivery ledger only",
}

func TestQueueStatusTransitionsCoverWorkerQueue(t *testing.T) {
	queueType := reflect.TypeFor[worker.WorkerQueue]()
	for i := range queueType.NumMethod() {
		name := queueType.Method(i).Name
		_, transition := queueStatusTransitions[name]
		_, exempt := queueMethodsWithoutStatusWrites[name]
		if transition == exempt {
			t.Errorf("WorkerQueue.%s must be exactly one of a status transition or a reasoned exemption", name)
		}
	}
	for name := range queueStatusTransitions {
		if _, ok := queueType.MethodByName(name); !ok {
			t.Errorf("status transition %s is not a WorkerQueue method", name)
		}
	}
	for name := range queueMethodsWithoutStatusWrites {
		if _, ok := queueType.MethodByName(name); !ok {
			t.Errorf("exemption %s is not a WorkerQueue method", name)
		}
	}
}

// seedTaskWithStatus brings one job into status through queue transitions.
func seedTaskWithStatus(t *testing.T, status api.WorkerStatus) (worker.WorkerQueue, worker.WorkerTasks, string) {
	t.Helper()
	database, queue, tasks := newMatrixQueue(t)
	jobID := workerseed.Send(t, database, queue, api.WorkerTask{
		ParentSessionID: "parent-1",
		AgentType:       "implementer",
		Prompt:          "matrix task",
		Brief:           "fixture",
	}).JobID
	workerseed.OpenChat(t, database, queue, jobID)
	if status != api.WorkerStatusPending {
		workerseed.Reach(t, database, queue, workerseed.Claim(t, queue, jobID), status)
	}
	if task := matrixTask(t, tasks, jobID); task.Status != status {
		t.Fatalf("seeded status=%s want %s", task.Status, status)
	}
	return queue, tasks, jobID
}

func matrixTask(t *testing.T, tasks worker.WorkerTasks, jobID string) *api.WorkerTask {
	t.Helper()
	task, ok := tasks.Get(jobID)
	if !ok || task == nil {
		t.Fatalf("task %s not found", jobID)
	}
	return task
}

func TestTerminalWorkerStatusesRejectEveryTransition(t *testing.T) {

	for _, status := range api.AllWorkerStatusValues() {
		if !status.IsTerminal() {
			continue
		}
		for method, transition := range queueStatusTransitions {
			t.Run(string(status)+"/"+method, func(t *testing.T) {
				queue, tasks, jobID := seedTaskWithStatus(t, status)
				won, _ := transition(t.Context(), queue, jobID, matrixTask(t, tasks, jobID))
				if won {
					t.Fatalf("%s won on terminal status %s", method, status)
				}
				if got := matrixTask(t, tasks, jobID).Status; got != status {
					t.Fatalf("%s moved terminal status %s to %s", method, status, got)
				}
			})
		}
	}

}

func TestNonTerminalWorkerStatusesCancel(t *testing.T) {

	for _, status := range api.AllWorkerStatusValues() {
		if status.IsTerminal() {
			continue
		}
		t.Run(string(status), func(t *testing.T) {
			queue, tasks, jobID := seedTaskWithStatus(t, status)
			won, err := queue.CancelTransition(t.Context(), jobID, &api.WorkerResult{Status: "canceled"})
			testutil.FailErr(t, "cancel", err)
			if !won {
				t.Fatalf("cancel transition lost on non-terminal status %s", status)
			}
			if got := matrixTask(t, tasks, jobID).Status; got != api.WorkerStatusCanceled {
				t.Fatalf("cancel left %s at %s", status, got)
			}
			wonAgain, err := queue.CancelTransition(t.Context(), jobID, &api.WorkerResult{Status: "canceled"})
			testutil.FailErr(t, "second cancel", err)
			if wonAgain {
				t.Fatalf("second cancel transition won on already-canceled job")
			}
		})
	}

}

// resultStatusInputs enumerates both worker vocabularies plus an empty and an
// unrecognized value.
func resultStatusInputs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(value string) {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	for _, status := range api.AllWorkerStatusValues() {
		add(string(status))
	}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		add(string(status))
	}
	add("")
	add("unrecognized")
	return out
}

func TestCompleteSettlesOnlyADeclaredResultStatus(t *testing.T) {
	for _, status := range resultStatusInputs() {
		for _, summary := range []string{"", "The worker wrote text."} {
			t.Run(status+"/"+summary, func(t *testing.T) {
				database, queue, tasks := newMatrixQueue(t)
				id := workerseed.Send(t, database, queue, api.WorkerTask{
					ParentSessionID: "parent-1", AgentType: "implementer", Prompt: "work", Brief: "work",
				}).JobID
				claimed := workerseed.Claim(t, queue, id)
				changes := &api.WorkerChangeReport{ChangedPaths: []string{"kept.txt"}}
				sent := api.WorkerResult{
					Status: status, Summary: summary, ChangeReport: changes,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: summary},
				}
				committed, err := queue.Complete(t.Context(), claimed, sent)
				declared, ok := api.ParseWorkerSummaryStatus(status)
				if ok && declared == api.WorkerSummaryStatusNeedsDecision {
					// Suspension needs a pending decision; without one the claim stays held.
					if err == nil || committed {
						t.Fatalf("suspension without a decision committed=%v err=%v", committed, err)
					}
					return
				}
				testutil.FailErr(t, "complete", err)
				if !committed {
					t.Fatal("completion did not commit")
				}
				job, found := tasks.Get(id)
				if !found || job.Status != api.WorkerStatusComplete || job.Result == nil {
					t.Fatalf("settled job = %+v", job)
				}
				got := *job.Result
				if ok {
					if got.Status != status || got.HintCode != "" || got.Summary != summary || got.CompletionReport == nil {
						t.Fatalf("declared %q stored %+v", status, got)
					}
					return
				}
				if got.Status != string(api.WorkerSummaryStatusFailed) || got.HintCode != worker.WorkerResultStatusMissingCode {
					t.Fatalf("undeclared %q stored status %q code %q", status, got.Status, got.HintCode)
				}
				if got.Summary != "" || got.CompletionReport != nil || got.ChangeReport == nil || len(got.ChangeReport.ChangedPaths) != 1 {
					t.Fatalf("undeclared %q kept %+v", status, got)
				}
			})
		}
	}
}
