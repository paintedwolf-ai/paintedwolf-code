package execution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// failingTurns fails the one read or repair that a case names.
type failingTurns struct {
	store.TurnRepository
	step string
	err  error
}

func (f failingTurns) at(step string) error {
	if f.step == step {
		return f.err
	}
	return nil
}

func (f failingTurns) ListPendingModelOutputProjectionsForSession(ctx context.Context, sessionID string) ([]store.PendingModelOutputProjection, error) {
	if err := f.at("outputs"); err != nil {
		return nil, err
	}
	return f.TurnRepository.ListPendingModelOutputProjectionsForSession(ctx, sessionID)
}

func (f failingTurns) RecoverTurnsForSession(ctx context.Context, sessionID string) ([]store.Turn, error) {
	if err := f.at("turns"); err != nil {
		return nil, err
	}
	return f.TurnRepository.RecoverTurnsForSession(ctx, sessionID)
}

func (f failingTurns) ListUnsettledLiveDrafts(ctx context.Context, sessionID string) ([]string, error) {
	if err := f.at("drafts"); err != nil {
		return nil, err
	}
	return f.TurnRepository.ListUnsettledLiveDrafts(ctx, sessionID)
}

func (f failingTurns) LatestTurnHeadState(ctx context.Context, sessionID string) (store.TurnHeadState, error) {
	if err := f.at("head"); err != nil {
		return store.TurnHeadState{}, err
	}
	return f.TurnRepository.LatestTurnHeadState(ctx, sessionID)
}

// After a panic the chat takes prompts again whichever repair fails, and the
// failure is returned.
func TestPanicRecoveryFreesTheChatWhicheverRepairFails(t *testing.T) {
	for _, step := range []string{"outputs", "turns", "drafts", "answer", "head"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			st := store.NewSQL(testdbfixture.Open(t, "panic.db"))
			testdbseed.InsertSession(t, st.DB(), "chat", testdbseed.DefaultProjectID)
			_, err := st.Turns.BeginTurn(ctx, store.TurnStart{
				SessionID: "chat", ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
				SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), "chat", string(store.TurnOriginUser))},
			})
			testutil.FailErr(t, "begin turn", err)
			testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, "chat", api.SessionStatusBusy))

			turns := failingTurns{TurnRepository: st.Turns, step: step, err: errors.New(step + " failed")}
			recovery := NewRecovery(st.Sessions, turns, transcript.New(st.Sessions, st.Transcript, turns, st.People, nil), NewStatus(st.Sessions, st.Transcript), nil, nil)
			recovery.SetFinishAnswered(func(context.Context, string) error { return turns.at("answer") })

			if err := recovery.RecoverOrphanedTurnsForSession(ctx, "chat"); !errors.Is(err, turns.err) {
				t.Errorf("recovery returned %v, want the failed step", err)
			}
			sess, err := st.Sessions.Get(ctx, "chat")
			testutil.FailErr(t, "read chat", err)
			if sess.Status != api.SessionStatusIdle {
				t.Errorf("chat is %s after the recovery", sess.Status)
			}
		})
	}
}
