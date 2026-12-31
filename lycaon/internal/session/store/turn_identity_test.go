package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The store begins no turn that a restart would lose: after the app is lost,
// something asks for every turn it began, and that finds the same one.
func TestEveryTurnThatBeginsIsFoundAfterARestart(t *testing.T) {
	for _, origin := range []TurnOrigin{TurnOriginUser, TurnOriginLoopWake, TurnOriginWorker} {
		for _, receipt := range []bool{false, true} {
			for _, job := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/receipt=%t/job=%t", origin, receipt, job), func(t *testing.T) {
					ctx := t.Context()
					st := openTurnSQLStore(t)
					sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
					testutil.FailErr(t, "create session", err)
					start := TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: origin, InputJSON: "{}", SubmissionIDs: []string{" "}}
					if receipt {
						from := PromptSubmissionOriginUser
						if origin == TurnOriginLoopWake {
							from = PromptSubmissionOriginLoopWake
						}
						row, claimed, err := st.Submissions.ClaimPromptSubmission(ctx, admitTestPrompt(t, st, sess, from).ID)
						testutil.FailErr(t, "claim receipt", err)
						if !claimed {
							t.Fatal("the receipt was not waiting")
						}
						start.SubmissionIDs = []string{row.ID}
					}
					if job {
						start.WorkerJobID = "job"
						testdbseed.InsertWorkerJob(t, st.DB(), start.WorkerJobID, "child")
					}
					jobRunsAgain := job && origin == TurnOriginWorker

					first, err := st.Turns.BeginTurn(ctx, start)
					if err != nil {
						if !errors.Is(err, ErrTurnUnrecoverable) || receipt || jobRunsAgain {
							t.Fatalf("begin turn: %v", err)
						}
						return
					}
					_, err = st.Turns.RecoverTurns(ctx)
					testutil.FailErr(t, "recover turns", err)
					waiting, err := st.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover receipts", err)
					if !jobRunsAgain && !slices.Contains(queuedPromptIDs(waiting), start.SubmissionIDs[0]) {
						t.Fatal("the turn began, and nothing asks for it after the restart")
					}
					start.ID = uuid.NewString()
					second, err := st.Turns.BeginTurn(ctx, start)
					testutil.FailErr(t, "run turn again", err)
					if second.Turn.ID != first.Turn.ID {
						t.Fatalf("the restart ran turn %s, want %s again", second.Turn.ID, first.Turn.ID)
					}
				})
			}
		}
	}
}

func queuedPromptIDs(ps []QueuedPrompt) []string {
	if len(ps) == 0 {
		return nil
	}
	ids := make([]string, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	return ids
}
