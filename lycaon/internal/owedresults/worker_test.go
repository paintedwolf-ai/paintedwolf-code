package owedresults_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func owedParentQueue(t *testing.T, parent, child string) (*db.Store, *worker.SQLQueue) {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, child, parent)
	queue := worker.NewSQLServices(database, 1).Queue
	content := sourceblob.New(filepath.Join(db.DataDir(database), "source-content"))
	queue.Branches.SetBaselineStore(workspacebaseline.New(database, content, filepath.Join(db.DataDir(database), "worker-baselines")))
	return database, queue
}

func claimJob(t *testing.T, queue *worker.SQLQueue) *api.WorkerTask {
	t.Helper()
	claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job", err)
	return claimed
}

// claimChildJob queues a job of parent and starts it in child.
func claimChildJob(t *testing.T, database *db.Store, queue *worker.SQLQueue, parent, child string) *api.WorkerTask {
	t.Helper()
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parent, ProjectID: testdbseed.DefaultProjectID, AgentType: "explorer",
		Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job", err)
	claimed := claimJob(t, queue)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET child_session_id = ? WHERE id = ?`, child, jobID)
	testutil.FailErr(t, "bind child", err)
	testdbseed.InsertWorkerRound(t, database, jobID)
	return claimed
}

// A session is owed exactly the finishes it cannot know of: the question a job
// parked with until it is answered or the job ends, then the job's end, except
// one its own coordinator asked for.
func TestJobEndsLeaveTheirSessionOwed(t *testing.T) {
	const parent, child = "parent", "child"
	for _, asks := range []bool{false, true} {
		for _, end := range []string{"complete", "failed", "stopped by a person", "stopped by the coordinator"} {
			t.Run(fmt.Sprintf("asks=%t/%s", asks, end), func(t *testing.T) {
				ctx := t.Context()
				database, queue := owedParentQueue(t, parent, child)
				owed := func() []string {
					t.Helper()
					rows, err := owedresults.Open(ctx, database, parent)
					testutil.FailErr(t, "read owed results", err)
					var out []string
					for _, row := range rows {
						out = append(out, fmt.Sprintf("%s attempt %d", row.Kind, row.Attempt))
					}
					return out
				}
				expect := func(step string, want ...string) {
					t.Helper()
					if got := owed(); !slices.Equal(got, want) {
						t.Fatalf("%s: owed %v, want %v", step, got, want)
					}
				}
				claimed := claimChildJob(t, database, queue, parent, child)
				jobID := claimed.ID
				var err error
				expect("while the job runs")

				stopped := end != "complete" && end != "failed"
				if asks {
					decisions := sessiondecisions.NewSQL(database)
					_, err := decisions.Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child, WorkerID: jobID, Question: "Which?", Options: []string{"A", "B"}})
					testutil.FailErr(t, "ask", err)
					_, err = queue.Complete(ctx, claimed, api.WorkerResult{Status: "needs_decision", Summary: "Waiting"})
					testutil.FailErr(t, "park job", err)
					expect("parked with its question", "worker_question attempt 1")
					if !stopped {
						decision, _, err := decisions.Get(ctx, child)
						testutil.FailErr(t, "read question", err)
						testutil.FailErr(t, "answer", worker.NewSQLDecisionResolver(sessionstore.NewSQL(database), queue).
							Resolve(ctx, decision, api.Message{Role: api.MessageRoleUser, Content: "A"}))
						expect("answered")
						claimed = claimJob(t, queue)
					}
				}
				attempt := claimed.Attempt
				switch end {
				case "complete":
					_, err = queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "Done"})
				case "failed":
					_, err = queue.Fail(ctx, claimed, fmt.Errorf("model refused"))
				case "stopped by the coordinator":
					_, err = queue.RequestCancellation(ctx, jobID, workerrecords.NewStop(workerrecords.StopByCoordinator, "no longer needed"))
					testutil.FailErr(t, "record the coordinator's stop", err)
					fallthrough
				case "stopped by a person":
					err = queue.Cancel(ctx, jobID, nil)
				}
				testutil.FailErr(t, "end job", err)
				if end == "stopped by the coordinator" {
					expect("ended by the coordinator")
					return
				}
				expect("ended", fmt.Sprintf("worker_result attempt %d", attempt))
			})
		}
	}
}

// A job's outcome and the row that owes it to the session are one write: when
// either is refused, neither is there, and the same end then records both.
func TestJobEndAndOwedRowAreOneWrite(t *testing.T) {
	const parent, child = "parent", "child"
	ends := map[string]func(*testing.T, *worker.SQLQueue, *api.WorkerTask) error{
		"completing": func(t *testing.T, queue *worker.SQLQueue, job *api.WorkerTask) error {
			_, err := queue.Complete(t.Context(), job, api.WorkerResult{Status: "complete", Summary: "Done"})
			return err
		},
		"failing": func(t *testing.T, queue *worker.SQLQueue, job *api.WorkerTask) error {
			_, err := queue.Fail(t.Context(), job, errors.New("model refused"))
			return err
		},
		"cancelling": func(t *testing.T, queue *worker.SQLQueue, job *api.WorkerTask) error {
			return queue.Cancel(t.Context(), job.ID, nil)
		},
	}
	for name, end := range ends {
		for _, refused := range []string{"INSERT ON owed_results", "UPDATE ON worker_jobs"} {
			t.Run(name+"/"+refused, func(t *testing.T) {
				ctx := t.Context()
				database, queue := owedParentQueue(t, parent, child)
				claimed := claimChildJob(t, database, queue, parent, child)
				state := func() (status string, owed int) {
					t.Helper()
					testutil.FailErr(t, "read job", database.QueryRowContext(ctx, `SELECT status FROM worker_jobs WHERE id = ?`, claimed.ID).Scan(&status))
					rows, err := owedresults.Open(ctx, database, parent)
					testutil.FailErr(t, "read owed results", err)
					return status, len(rows)
				}
				running, _ := state()

				_, err := database.ExecContext(ctx, "CREATE TRIGGER refuse_end AFTER "+refused+" BEGIN SELECT RAISE(ABORT, 'refused'); END")
				testutil.FailErr(t, "install refusal", err)
				if err := end(t, queue, claimed); err == nil {
					t.Fatal("the end was accepted without all of its writes")
				}
				if status, owed := state(); status != running || owed != 0 {
					t.Fatalf("a refused end left status %q with %d owed, want %q with none", status, owed, running)
				}

				_, err = database.ExecContext(ctx, "DROP TRIGGER refuse_end")
				testutil.FailErr(t, "remove refusal", err)
				testutil.FailErr(t, "end job", end(t, queue, claimed))
				if status, owed := state(); status == running || owed != 1 {
					t.Fatalf("the end left status %q with %d owed, want an ended job with one", status, owed)
				}
			})
		}
	}
}

// A watch on a worker is told of every question it asks. The watch learns of a
// question before the job is suspended, and the coordinator may have been shown
// an earlier question of the same job.
func TestAWatchIsToldOfEachQuestionOfAWorker(t *testing.T) {
	const parent, child = "parent", "child"
	ctx := t.Context()
	database, queue := owedParentQueue(t, parent, child)
	claimed := claimChildJob(t, database, queue, parent, child)
	watches := watch.NewStore(database, nil, watch.ProjectRootAuthority(database))
	owner := watch.SessionOwner(parent)
	owner.ProjectID = testdbseed.DefaultProjectID
	_, err := watches.Register(ctx, watch.RegisterRequest{
		Owner: owner, Repeat: true, ExpiresAt: time.Now().Add(time.Hour),
		Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed", Handles: []string{claimed.ID}}},
	})
	testutil.FailErr(t, "watch the worker", err)
	decisions := sessiondecisions.NewSQL(database)
	decisions.SetOnChanged(func(ctx context.Context, childSessionID string) {
		testutil.FailErr(t, "tell the watches", watches.RecordWorkerDecisions(ctx, childSessionID))
	})
	resolver := worker.NewSQLDecisionResolver(sessionstore.NewSQL(database), queue)

	for i, question := range []string{"Which?", "And then?"} {
		if i > 0 {
			claimed = claimJob(t, queue)
		}
		_, err := decisions.Put(ctx, api.WorkerDecisionRequest{
			ChildSessionID: child, WorkerID: claimed.ID, Question: question, Options: []string{"A", "B"},
		})
		testutil.FailErr(t, "ask", err)
		batch, _, err := watch.ReserveCollectBatch(ctx, watches, owner, inject.WatchDestination{Key: question})
		testutil.FailErr(t, "collect matches", err)
		if len(batch.Matches) != 1 || !strings.Contains(string(batch.Matches[0].Evidence), question) {
			t.Fatalf("question %d: the watch told %+v, want %q", i+1, batch.Matches, question)
		}
		testutil.FailErr(t, "commit matches", watch.CommitCollectBatch(ctx, watches, parent, batch.DeliveryID))
		_, err = queue.Complete(ctx, claimed, api.WorkerResult{Status: "needs_decision", Summary: "Waiting"})
		testutil.FailErr(t, "suspend", err)
		if owed, err := owedresults.Open(ctx, database, parent); err != nil || len(owed) != 0 {
			t.Fatalf("question %d is still owed after the watch told it: %+v, %v", i+1, owed, err)
		}
		decision, _, err := decisions.Get(ctx, child)
		testutil.FailErr(t, "read question", err)
		testutil.FailErr(t, "answer", resolver.Resolve(ctx, decision, api.Message{Role: api.MessageRoleUser, Content: "A"}))
	}
}

// A question that cannot be owed is not stored either.
func TestAQuestionIsStoredOnlyWithItsOwedRow(t *testing.T) {
	const parent, child = "parent", "child"
	ctx := t.Context()
	database, queue := owedParentQueue(t, parent, child)
	claimed := claimChildJob(t, database, queue, parent, child)
	decisions := sessiondecisions.NewSQL(database)
	_, err := database.ExecContext(ctx, "CREATE TRIGGER refuse_row AFTER INSERT ON owed_results BEGIN SELECT RAISE(ABORT, 'refused'); END")
	testutil.FailErr(t, "install refusal", err)
	_, err = decisions.Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child, WorkerID: claimed.ID, Question: "Which?", Options: []string{"A", "B"}})
	if err == nil {
		t.Fatal("the question was accepted without its owed row")
	}
	if _, stored, err := decisions.Get(ctx, child); err != nil || stored {
		t.Fatalf("a refused question is stored: %v, %v", stored, err)
	}
}

// A coordinator shown a question is owed the one the worker asks in its place,
// and is not owed the same question again.
func TestAReplacedQuestionIsOwedAndARepeatedOneIsNot(t *testing.T) {
	const parent, child = "parent", "child"
	ctx := t.Context()
	database, queue := owedParentQueue(t, parent, child)
	claimed := claimChildJob(t, database, queue, parent, child)
	decisions := sessiondecisions.NewSQL(database)
	for i, step := range []struct {
		question string
		owed     int
	}{{"Which?", 1}, {"Which?", 0}, {"Or that?", 1}, {"Or that?", 0}} {
		_, err := decisions.Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child, WorkerID: claimed.ID, Question: step.question, Options: []string{"A", "B"}})
		testutil.FailErr(t, "ask", err)
		tx, err := database.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin", err)
		closed, err := owedresults.CloseSourcesTx(ctx, tx, parent, owedresults.ClosedBySubscription, fmt.Sprintf("message-%d", i),
			map[owedresults.Kind][]string{owedresults.KindWorkerQuestion: {claimed.ID}})
		testutil.FailErr(t, "show what is owed", err)
		testutil.FailErr(t, "commit", tx.Commit())
		if len(closed) != step.owed {
			t.Fatalf("step %d asks %q: %d questions were owed, want %d", i+1, step.question, len(closed), step.owed)
		}
	}
}
