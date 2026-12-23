package worker

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A session is owed exactly the finishes it cannot know of: the question a job
// parked with until it is answered or the job ends, then the job's end, except
// one its own coordinator asked for.
func TestJobEndsLeaveTheirSessionOwed(t *testing.T) {
	const parent, child = "parent", "child"
	for _, asks := range []bool{false, true} {
		for _, end := range []string{"complete", "failed", "stopped by a person", "stopped by the coordinator"} {
			t.Run(fmt.Sprintf("asks=%t/%s", asks, end), func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "store.db")
				testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
				testdbseed.InsertSession(t, database, child, testdbseed.DefaultProjectID)
				queue := newTestQueueOnDatabase(database, 1)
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
				claim := func() *api.WorkerTask {
					t.Helper()
					claimed, err := queue.ClaimNext(ctx, ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
					testutil.FailErr(t, "claim job", err)
					return claimed
				}
				jobID, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: parent, ProjectID: testdbseed.DefaultProjectID, AgentType: "explorer",
					Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue job", err)
				claimed := claim()
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET child_session_id = ? WHERE id = ?`, child, jobID)
				testutil.FailErr(t, "bind child", err)
				testdbseed.InsertWorkerRound(t, database, jobID)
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
						testutil.FailErr(t, "answer", NewSQLDecisionResolver(sessionstore.NewSQL(database), queue).
							Resolve(ctx, decision, api.Message{Role: api.MessageRoleUser, Content: "A"}))
						expect("answered")
						claimed = claim()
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
