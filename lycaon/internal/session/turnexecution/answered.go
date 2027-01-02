package turnexecution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/session/postturn"
	"github.com/lycaon/lycaon/internal/session/store"
)

// FinishAnsweredTurns does for turns that recovery completed from their stored
// answer what follows an answer: the checks after the turn and its closeout.
// Without a session id it finishes those of every session.
func (m *Service) FinishAnsweredTurns(ctx context.Context, sessionID string) error {
	turns, err := m.turnStore.ListAnsweredTurns(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list turns ended by their answer: %w", err)
	}
	return bootrecovery.Each(ctx, "answered turn", turns, func(turn store.AnsweredTurn) string { return turn.TurnID }, m.finishAnsweredTurn)
}

func (m *Service) finishAnsweredTurn(ctx context.Context, turn store.AnsweredTurn) error {
	sess, err := m.sessionStore.Get(ctx, turn.SessionID)
	if err != nil {
		return err
	}
	answer, err := m.Transcript.Message(ctx, turn.SessionID, turn.MessageID)
	// Without its message, as after a rewind, the turn has only its end to record.
	if err != nil && !errors.Is(err, store.ErrMessageNotFound) {
		return err
	}
	// One chat whose workflow or profile cannot be read must not stop the start.
	profileID, err := m.Preparation.Profiles.PromptToolProfile(ctx, sess)
	if err != nil {
		slog.WarnContext(ctx, "profile of an answered turn unavailable", "session_id", turn.SessionID, "error", err)
	}
	if err := m.PostTurn.After(ctx, postturn.Ended{
		SessionID: turn.SessionID, ProfileID: profileID, AnswerID: turn.MessageID, Tools: turn.Tools,
	}); err != nil {
		slog.WarnContext(ctx, "check after an answered turn", "session_id", turn.SessionID, "error", err)
	}
	return m.turnStore.CloseAnsweredTurn(ctx, turn, answer)
}
