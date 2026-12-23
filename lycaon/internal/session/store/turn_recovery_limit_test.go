package store

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Over every short history of how the app ended, a turn runs again by itself
// after the first loss and waits after a second one in a row, whatever started
// it. Only the app's own exit and a person going on leave its recovery intact.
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
				ctx := t.Context()
				st := openTurnSQLStore(t)
				sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				start := TurnStart{ID: uuid.NewString(), SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: origin, InputJSON: "{}"}
				if origin == TurnOriginWorker {
					start.WorkerJobID = "job"
					testdbseed.InsertWorkerJob(t, st.core.db, "job", "child")
				}
				run := func() TurnExecution {
					t.Helper()
					execution, err := st.Turns.BeginTurn(ctx, start)
					testutil.FailErr(t, "run turn", err)
					// Past its first request, so the rule for an unanswered
					// request of a person does not decide.
					testutil.FailErr(t, "enter tool phase", st.Turns.CheckpointTurn(ctx, execution.Turn.ID, execution.Attempt.ID, TurnPhaseTools, "{}"))
					return execution
				}
				current, running, recovered := run(), true, false
				for i, step := range history {
					var again bool
					switch step {
					case continues:
						if running {
							return // Nothing waits for the person.
						}
						current, running, recovered = run(), true, false
						continue
					case exit:
						if running {
							testutil.FailErr(t, "exit", st.Turns.SettleTurn(ctx, current.Turn.ID, current.Attempt.ID, TurnStatusInterrupted, "", "", "shutdown", TurnStopAppExit))
						} else {
							return // The app ended with nothing running.
						}
						again = origin == TurnOriginLoopWake
					case loss:
						if !running {
							return
						}
						again, recovered = !recovered, true
					}
					turns, err := st.Turns.RecoverTurns(ctx)
					testutil.FailErr(t, "recover", err)
					if got := len(turns) == 1; got != again {
						t.Fatalf("after %v: runs again = %t, want %t", history[:i+1], got, again)
					}
					if running = again; running {
						current = run()
					}
				}
			})
		}
	}
}
