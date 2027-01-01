package guidancedelivery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/session/store"
)

// SaveNotice writes a notice into a chat now, in the form in which a queued one
// arrives there, so that it outlives a restart. It starts no turn. A chat that
// already has the message, or that is gone, needs nothing more. The chat has to
// be at rest; the notice stands after the results of the calls it made before.
func (m *Service) SaveNotice(ctx context.Context, sessionID, messageID string, id anchor.ID, vars map[string]any) error {
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := m.transcriptStore.GetMessage(ctx, sessionID, messageID); !errors.Is(err, store.ErrMessageNotFound) {
		return err
	}
	if m.toolResults != nil {
		if err := m.toolResults.ReconcileToolResults(ctx, sessionID); err != nil {
			return err
		}
	}
	if m.requestReader == nil {
		return fmt.Errorf("notice reader not configured")
	}
	reader, err := m.requestReader(ctx, sess, nil)
	if err != nil {
		return fmt.Errorf("read what the chat is shown: %w", err)
	}
	if !reader.Valid() {
		return fmt.Errorf("notice for %s has no reader", sessionID)
	}
	rendered, err := m.anchors.Render(ctx, sessionID, id, anchor.Envelope{Vars: vars}, kick.CoordinatorKickRenderContext{Reader: reader})
	if err != nil {
		return err
	}
	msg := hostKickMessage(messageID, id.String(), rendered.Text, rendered.Parts, time.Now().UTC())
	err = m.transcript.Append(ctx, sessionID, msg)
	if errors.Is(err, store.ErrDuplicateMessageID) {
		return nil
	}
	if err != nil {
		// The chat can be deleted while the notice is made.
		if _, gone := m.sessionStore.Get(ctx, sessionID); errors.Is(gone, store.ErrSessionNotFound) {
			return nil
		}
	}
	return err
}
