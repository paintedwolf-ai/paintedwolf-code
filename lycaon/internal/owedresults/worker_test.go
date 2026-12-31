package owedresults_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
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
					_, err = database.ExecContext(ctx, `UPDATE workers SET stopped_by_coordinator = 1
						WHERE id = (SELECT worker_id FROM worker_rounds WHERE job_id = ?)`, jobID)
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
		"asking": func(t *testing.T, queue *worker.SQLQueue, job *api.WorkerTask) error {
			_, err := queue.Complete(t.Context(), job, api.WorkerResult{Status: "needs_decision", Summary: "Waiting"})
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
				if name == "asking" {
					_, err := sessiondecisions.NewSQL(database).Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child, WorkerID: claimed.ID, Question: "Which?", Options: []string{"A", "B"}})
					testutil.FailErr(t, "ask", err)
				}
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
