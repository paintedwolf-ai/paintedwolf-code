package submissions

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// readableFaults is a database whose consistent reads always succeed.
type readableFaults struct {
	*testdbfixture.FailOnce
	database *db.Store
}

func (r readableFaults) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	return r.database.BeginReadTx(ctx)
}

// owedTurn is a session whose turns ask the store before and after they begin.
type owedTurn struct {
	svc       *Service
	st        *store.Repositories
	faults    *testdbfixture.FailOnce
	sessionID string
	began     int
	// refuse is why a turn does not begin, if set.
	refuse error
}

func newOwedTurn(t *testing.T) *owedTurn {
	t.Helper()
	database := testdbfixture.Open(t, "owed.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	o := &owedTurn{faults: &testdbfixture.FailOnce{Handle: database}}
	o.st = store.NewSQL(readableFaults{o.faults, database})
	sess, err := o.st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	o.sessionID = sess.ID
	o.svc = New(o.st.Sessions, o.st.Submissions, o.st.People, queue.New(), lifecycle.New(o.st.Sessions),
		nil, nil, nil, &submissionstate.Service{}, &promptstate.MutexRegistry{},
		func(ctx context.Context, _ lifecycle.Turn, _ string, _ promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
			defer lock.Unlock()
			if o.refuse != nil {
				return nil, o.refuse
			}
			if _, err := o.st.Sessions.Get(ctx, o.sessionID); err != nil {
				return nil, err
			}
			submissionstate.MarkTurnStored(ctx)
			o.began++
			return &promptresult.Result{}, nil
		}, nil, func(context.Context, string) bool { return true },
		func(ctx context.Context, sessionID string) (bool, error) {
			_, err := o.st.Sessions.Get(ctx, sessionID)
			return false, err
		})
	return o
}

func (o *owedTurn) wake(ctx context.Context, receiptID, jobID string) error {
	_, err := o.svc.HostTurnWithAdmission(ctx, o.sessionID, store.PromptSubmissionOriginLoopWake, promptinput.Input{
		TurnKind: turnkind.HostSignal, SubmissionID: receiptID, WorkerJobID: jobID, Text: "the wait ended",
		HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: string(anchor.LoopWake)},
	}, nil)
	return err
}

// Whichever step fails before a wake's turn begins, the wake is told that the
// turn is owed, and asking again begins it once from the same receipt.
func TestAWakesTurnIsOwedUntilItBegins(t *testing.T) {
	again := map[string]func(ctx context.Context, o *owedTurn, receiptID string) error{
		"by its receipt": func(ctx context.Context, o *owedTurn, receiptID string) error {
			_, err := o.svc.ResumeHostTurn(ctx, o.sessionID, receiptID)
			return err
		},
		"by its worker's next attempt": func(ctx context.Context, o *owedTurn, _ string) error {
			_, err := o.svc.PromptWorker(ctx, o.sessionID, "job", "")
			return err
		},
	}
	for name, ask := range again {
		t.Run(name, func(t *testing.T) {
			for nth := 1; ; nth++ {
				o := newOwedTurn(t)
				receiptID := uuid.NewString()
				var err error
				o.faults.During("", nth, func() { err = o.wake(t.Context(), receiptID, "job") })
				failed := o.faults.Fired()
				var unbegun *loopwake.UnbegunTurnError
				switch owed := errors.As(err, &unbegun); {
				case owed && o.began != 0:
					t.Fatalf("step %d: a turn that began is owed: %v", nth, err)
				case !owed && o.began != 1:
					t.Fatalf("step %d: the wake is not told of its turn: %v", nth, err)
				case owed && unbegun.ReceiptID == "":
					testutil.FailErr(t, "ask for the turn anew", o.wake(t.Context(), receiptID, "job"))
				case owed:
					testutil.FailErr(t, "ask for the turn again", ask(t.Context(), o, unbegun.ReceiptID))
				}
				if o.began != 1 {
					t.Fatalf("step %d: the turn began %d times", nth, o.began)
				}
				if !failed {
					testutil.FailErr(t, "run an undisturbed wake", err)
					row, err := o.st.Submissions.GetPromptSubmission(t.Context(), receiptID)
					testutil.FailErr(t, "read the receipt", err)
					if nth == 1 || row.Status != store.PromptSubmissionComplete {
						t.Fatalf("after %d steps the receipt is %s", nth-1, row.Status)
					}
					return
				}
			}
		})
	}
}

// A turn that is refused for a stated reason is not owed.
func TestARefusedWakeClosesItsReceipt(t *testing.T) {
	for _, refuse := range []error{lifecycle.ErrStopping, store.ErrSessionNotFound, context.Canceled} {
		o := newOwedTurn(t)
		o.refuse = refuse
		receiptID := uuid.NewString()
		err := o.wake(t.Context(), receiptID, "")
		var unbegun *loopwake.UnbegunTurnError
		if !errors.Is(err, refuse) || errors.As(err, &unbegun) {
			t.Fatalf("a refusal by %v is told as %v", refuse, err)
		}
		row, err := o.st.Submissions.GetPromptSubmission(t.Context(), receiptID)
		testutil.FailErr(t, "read the receipt", err)
		if row.Status != store.PromptSubmissionInterrupted && row.Status != store.PromptSubmissionFailed {
			t.Fatalf("a refusal by %v leaves the receipt %s", refuse, row.Status)
		}
	}
}
