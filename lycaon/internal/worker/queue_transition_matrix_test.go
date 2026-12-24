package worker_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func newMatrixQueue(t *testing.T) *worker.SQLQueue {
	database := testdbfixture.Open(t, "matrix.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	return worker.NewSQLServices(database, 1).Queue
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
		return q.RequestCancellation(ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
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
		return q.CancelTransition(ctx, jobID, &api.WorkerResult{Status: "canceled"}, nil)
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
	"WithTaskAdmission":               "admission gate around a caller's transition",
	"Enqueue":                         "creates a new job",
	"PrepareEnqueue":                  "fills fields before a job exists",
	"PublishEnqueued":                 "publishes an event for an existing row",
	"List":                            "read",
	"ListSessionPage":                 "read",
	"ListBySession":                   "read",
	"ListByWorkflowRunID":             "read",
	"ListCancellationRequestsByRunID": "read",
	"ListByWorkspacePath":             "read",
	"Get":                             "read",
	"ReadTask":                        "read",
	"GetLatestByChildSessionID":       "read",
	"SetChildSessionID":               "binds the child session only",
	"PublishWorkerProgress":           "progress snapshot only",
	"RenewClaim":                      "extends a running lease only",
	"ListPendingOutcomes":             "read",
	"MarkOutcomeDelivered":            "delivery ledger only",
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
func seedTaskWithStatus(t *testing.T, status api.WorkerStatus) (worker.WorkerQueue, string) {
	t.Helper()
	ctx := t.Context()
	queue := newMatrixQueue(t)
	jobID, err := queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "matrix task",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	testutil.FailErr(t, "bind child", queue.SetChildSessionID(ctx, jobID, "child-1"))

	claim := func() *api.WorkerTask {
		claimed, err := queue.ClaimNext(ctx, matrixClaim)
		testutil.FailErr(t, "claim", err)
		return claimed
	}
	settle := func(step string, won bool, err error) {
		testutil.FailErr(t, step, err)
		if !won {
			t.Fatalf("%s lost on a freshly claimed job", step)
		}
	}
	switch status {
	case api.WorkerStatusPending:
	case api.WorkerStatusHeld:
		testutil.FailErr(t, "hold", queue.Hold(ctx, jobID))
	case api.WorkerStatusRunning:
		claim()
	case api.WorkerStatusWaiting:
		won, err := queue.Park(ctx, claim())
		settle("park", won, err)
	case api.WorkerStatusComplete:
		won, err := queue.Complete(ctx, claim(), api.WorkerResult{Status: "complete"})
		settle("complete", won, err)
	case api.WorkerStatusFailed:
		won, err := queue.Fail(ctx, claim(), errors.New("seeded failure"))
		settle("fail", won, err)
	case api.WorkerStatusCanceled:
		testutil.FailErr(t, "cancel", queue.Cancel(ctx, jobID, &api.WorkerResult{Status: "canceled"}))
	default:
		t.Fatalf("no seeding path for worker status %s", status)
	}
	if task := matrixTask(t, queue, jobID); task.Status != status {
		t.Fatalf("seeded status=%s want %s", task.Status, status)
	}
	return queue, jobID
}

func matrixTask(t *testing.T, queue worker.WorkerQueue, jobID string) *api.WorkerTask {
	t.Helper()
	task, ok := queue.Get(jobID)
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
				queue, jobID := seedTaskWithStatus(t, status)
				won, _ := transition(t.Context(), queue, jobID, matrixTask(t, queue, jobID))
				if won {
					t.Fatalf("%s won on terminal status %s", method, status)
				}
				if got := matrixTask(t, queue, jobID).Status; got != status {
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
			queue, jobID := seedTaskWithStatus(t, status)
			won, err := queue.CancelTransition(t.Context(), jobID, &api.WorkerResult{Status: "canceled"}, nil)
			testutil.FailErr(t, "cancel", err)
			if !won {
				t.Fatalf("cancel transition lost on non-terminal status %s", status)
			}
			if got := matrixTask(t, queue, jobID).Status; got != api.WorkerStatusCanceled {
				t.Fatalf("cancel left %s at %s", status, got)
			}
			wonAgain, err := queue.CancelTransition(t.Context(), jobID, &api.WorkerResult{Status: "canceled"}, nil)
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
				project := testdbseed.DefaultProjectID
				queue := newMatrixQueue(t)
				id, err := queue.EnqueueWithProjectID(t.Context(), project, api.WorkerTask{
					ParentSessionID: "parent-1", ProjectID: project, AgentType: "implementer",
					Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue", err)
				claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: project, ClaimedBy: "poller"})
				testutil.FailErr(t, "claim", err)
				if claimed == nil || claimed.ID != id {
					t.Fatalf("claimed %+v, want %s", claimed, id)
				}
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
				job, found := queue.Get(id)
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
