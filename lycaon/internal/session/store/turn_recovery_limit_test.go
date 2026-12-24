package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Over every short history of how the app ended, a turn runs again by itself
// after the first loss and waits after a second one in a row, whatever started
// it. Only the app's own exit and a person going on leave its recovery intact.
// The turn that runs again is the same one, found by its receipt or its job.
func TestTurnRunsAgainAfterOneLoss(t *testing.T) {
	type step string
	const (
		loss      step = "loss"
		exit      step = "exit"
		continues step = "person continues"
	)
	var histories [][]step
	var grow func(prefix []step)
	grow = func(prefix []step) {
		if len(prefix) > 0 {
			histories = append(histories, prefix)
		}
		if len(prefix) == 4 {
			return
		}
		for _, next := range []step{loss, exit, continues} {
			grow(append(append([]step(nil), prefix...), next))
		}
	}
	grow(nil)
	for _, origin := range []TurnOrigin{TurnOriginUser, TurnOriginWorker, TurnOriginLoopWake} {
		for _, history := range histories {
			t.Run(fmt.Sprintf("%s/%v", origin, history), func(t *testing.T) {
				t.Parallel()
				origin := origin // Changes when a person goes on.
				ctx := t.Context()
				st := openTurnSQLStore(t)
				sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				job := ""
				if origin == TurnOriginWorker {
					job = "job"
					testdbseed.InsertWorkerJob(t, st.core.db, job, "child")
				}
				var current TurnExecution
				var receipt *PromptSubmission
				admit := func() {
					if origin != TurnOriginWorker {
						receipt = admitTestPrompt(t, st, sess, PromptSubmissionOrigin(origin))
					}
				}
				// Every run asks for a new turn, as the app does. Only the receipt or
				// the job tells the store that it is an earlier one.
				run := func(same bool) {
					t.Helper()
					start := TurnStart{ID: uuid.NewString(), SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: origin, InputJSON: "{}", WorkerJobID: job}
					if receipt != nil {
						claimed, won, err := st.Submissions.ClaimPromptSubmission(ctx, receipt.ID)
						testutil.FailErr(t, "claim receipt", err)
						if !won {
							t.Fatal("the receipt was not waiting")
						}
						receipt, start.SubmissionIDs = claimed, []string{claimed.ID}
					}
					execution, err := st.Turns.BeginTurn(ctx, start)
					testutil.FailErr(t, "run turn", err)
					if got := execution.Turn.ID == current.Turn.ID; got != same {
						t.Fatalf("ran turn %s after %s, want the same turn = %t", execution.Turn.ID, current.Turn.ID, same)
					}
					// Past its first request, so the rule for an unanswered
					// request of a person does not decide.
					testutil.FailErr(t, "enter tool phase", st.Turns.CheckpointTurn(ctx, execution.Turn.ID, execution.Attempt.ID, TurnPhaseTools, "{}"))
					current = execution
				}
				admit()
				run(false)
				running, recovered := true, false
				for i, step := range history {
					var again bool
					switch step {
					case continues:
						if running {
							return // Nothing waits for the person.
						}
						// The person's next message is a turn of its own; a worker's
						// job goes on with its turn.
						if origin != TurnOriginWorker {
							origin = TurnOriginUser
						}
						admit()
						run(origin == TurnOriginWorker)
						running, recovered = true, false
						continue
					case exit:
						if !running {
							return // The app ended with nothing running.
						}
						testutil.FailErr(t, "exit", st.Turns.SettleTurn(ctx, current.Turn.ID, current.Attempt.ID, TurnStatusInterrupted, "", "", "shutdown", TurnStopAppExit))
						if receipt != nil {
							testutil.FailErr(t, "close receipt", st.Submissions.FinishPromptSubmission(ctx, receipt.ID, receipt.ClaimToken, PromptSubmissionInterrupted, "", PromptSubmissionFailure{Message: "shutdown"}))
						}
						again = origin == TurnOriginLoopWake
					case loss:
						if !running {
							return
						}
						again, recovered = !recovered, true
					}
					turns, err := st.Turns.RecoverTurns(ctx)
					testutil.FailErr(t, "recover turns", err)
					waiting, err := st.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover receipts", err)
					var wantWaiting []string
					if again && receipt != nil {
						wantWaiting = []string{receipt.ID}
					}
					if got := len(turns) == 1; got != again || !slices.Equal(waiting, wantWaiting) {
						t.Fatalf("after %v: turn runs again = %t, receipts %v; want %t, %v", history[:i+1], got, waiting, again, wantWaiting)
					}
					if running = again; running {
						run(true)
					}
				}
			})
		}
	}
}
