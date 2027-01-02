package execution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

var errDamaged = errors.New("damaged")

// damagedTurns cannot list the drafts of one chat.
type damagedTurns struct {
	store.TurnRepository
	chat string
}

func (d damagedTurns) ListUnsettledLiveDrafts(ctx context.Context, sessionID string) ([]string, error) {
	if sessionID == d.chat {
		return nil, errDamaged
	}
	return d.TurnRepository.ListUnsettledLiveDrafts(ctx, sessionID)
}

// damagedSessions cannot end the turn of one chat.
type damagedSessions struct {
	store.SessionRepository
	chat string
}

func (d damagedSessions) SetSessionIdle(ctx context.Context, sessionID string, disposition api.SessionIdleDisposition) error {
	if sessionID == d.chat {
		return errDamaged
	}
	return d.SessionRepository.SetSessionIdle(ctx, sessionID, disposition)
}

// A start recovers the healthy chat beside a damaged one, whatever is damaged,
// and names the damaged chat without failing the step.
func TestStartRecoversTheChatsBesideADamagedOne(t *testing.T) {
	for _, damage := range []string{"output", "drafts", "status"} {
		t.Run(damage, func(t *testing.T) {
			ctx := t.Context()
			st := store.NewSQL(testdbfixture.Open(t, "start.db"))
			for _, chat := range []string{"a-damaged", "b-healthy"} {
				testdbseed.InsertSession(t, st.DB(), chat, testdbseed.DefaultProjectID)
				turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{
					SessionID: chat, ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
					SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), chat, string(store.TurnOriginUser))},
				})
				testutil.FailErr(t, "begin turn", err)
				calls := "[]"
				if damage == "output" && chat == "a-damaged" {
					calls = `{"not":"a list"}`
				}
				_, err = st.Turns.SettleModelOutput(ctx, store.ModelOutput{
					ID: "output-" + chat, TurnAttemptID: turn.Attempt.ID, SessionID: chat, Iteration: 1,
					MessageID: "message-" + chat, Content: "Reading.", ToolCallsJSON: calls, FinishReason: "stop",
				})
				testutil.FailErr(t, "settle output", err)
				testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, chat, api.SessionStatusBusy))
			}
			var turns store.TurnRepository = st.Turns
			var sessions store.SessionRepository = st.Sessions
			switch damage {
			case "drafts":
				turns = damagedTurns{st.Turns, "a-damaged"}
			case "status":
				sessions = damagedSessions{st.Sessions, "a-damaged"}
			}
			recovery := NewRecovery(sessions, turns, transcript.New(sessions, st.Transcript, turns, st.People, nil), NewStatus(sessions, st.Transcript), nil, nil)

			items, fault := bootrecovery.SplitItems(recovery.RecoverOrphanedTurns(ctx))
			if fault != nil {
				t.Errorf("one damaged chat failed the step: %v", fault)
			}
			if len(items) == 0 {
				t.Error("the damaged chat was not reported")
			}
			for _, item := range items {
				if item.ID != "a-damaged" {
					t.Errorf("reported %s %s: %v", item.Kind, item.ID, item.Err)
				}
			}
			healthy, err := st.Sessions.Get(ctx, "b-healthy")
			testutil.FailErr(t, "read healthy chat", err)
			if healthy.Status != api.SessionStatusIdle {
				t.Errorf("healthy chat is %s", healthy.Status)
			}
			message, err := st.Transcript.GetMessage(ctx, "b-healthy", "message-b-healthy")
			testutil.FailErr(t, "read healthy chat's output", err)
			if message.Content != "Reading." {
				t.Errorf("healthy chat's output is %q", message.Content)
			}
		})
	}
}
