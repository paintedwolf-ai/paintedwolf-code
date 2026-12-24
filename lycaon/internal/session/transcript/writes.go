package transcript

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return m.append(ctx, sessionID, msgs, nil)
}

// AppendWith appends msgs in one transaction with commit; an error from commit
// writes neither.
func (m *Service) AppendWith(ctx context.Context, sessionID string, commit func(*sql.Tx) error, msgs ...api.Message) error {
	return m.append(ctx, sessionID, msgs, commit)
}

// GetMessage reads one stored message, or store.ErrMessageNotFound.
func (m *Service) GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error) {
	if m == nil || m.transcriptStore == nil {
		return api.Message{}, fmt.Errorf("session store not configured")
	}
	return m.transcriptStore.GetMessage(ctx, sessionID, messageID)
}

func (m *Service) append(ctx context.Context, sessionID string, msgs []api.Message, commit func(*sql.Tx) error) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) {
		return fmt.Errorf("session store not configured")
	}
	if len(msgs) == 0 {
		return nil
	}
	stamped, err := m.Prepare(ctx, sessionID, msgs)
	if err != nil {
		return err
	}
	if m.workflows != nil {
		if err := m.workflows.Transcript.StampMessages(ctx, sessionID, stamped); err != nil {
			return err
		}
	}
	if commit == nil {
		err = m.transcriptStore.AppendMessages(ctx, sessionID, stamped...)
	} else {
		err = m.transcriptStore.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) {
			return stamped, commit(tx)
		})
	}
	if err != nil {
		return err
	}
	copy(msgs, stamped)
	m.PublishAppends(ctx, sessionID, stamped...)
	m.applyHeldProgramEffects(ctx, sessionID, stamped)
	return nil
}

func (m *Service) AppendMessage(ctx context.Context, sessionID string, msg api.Message) (api.Message, error) {
	rows := []api.Message{msg}
	if err := m.Append(ctx, sessionID, rows...); err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

func (m *Service) Update(ctx context.Context, sessionID, messageID string, msg api.Message) error {
	return m.updateWithGuard(ctx, sessionID, messageID, msg, nil)
}

// PromoteIfCurrent promotes a message to the transcript only if the durable
// worker parent generation and progress document version still match guard
// inside the same immediate SQLite write transaction.
func (m *Service) PromoteIfCurrent(ctx context.Context, sessionID, messageID string, msg api.Message, guard store.PromotionVersionGuard) error {
	return m.updateWithGuard(ctx, sessionID, messageID, msg, &guard)
}

func (m *Service) updateWithGuard(ctx context.Context, sessionID, messageID string, msg api.Message, guard *store.PromotionVersionGuard) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) {
		return fmt.Errorf("session store not configured")
	}
	if msg.ID == "" {
		msg.ID = messageID
	}
	existing, err := m.transcriptStore.GetMessage(ctx, sessionID, messageID)
	if err != nil {
		return err
	}
	merged := api.MergeMessagePatch(existing, msg)
	if existing.Content != merged.Content || (existing.Visibility != api.MessageVisibilityTranscript && merged.Visibility == api.MessageVisibilityTranscript) {
		if msg.NavigationRefs == nil {
			merged.NavigationRefs = nil
		}
		rows := []api.Message{merged}
		m.NavigationRefs(ctx, sessionID, rows)
		merged = rows[0]
	}
	merged = m.Screen(m.SecretContext(ctx, sessionID), merged)
	m.Streams.Flush(ctx, sessionID)
	if m.events != nil {
		m.events.FlushMessagePatches(ctx, sessionID)
	}
	if m.Outboxed() {
		merged = m.Streams.StampMessage(sessionID, merged)
	}
	var stored api.Message
	if guard != nil {
		if promoter, ok := m.transcriptStore.(store.GuardedMessagePromoter); ok {
			stored, err = promoter.PromoteMessageIfCurrent(ctx, sessionID, messageID, merged, *guard)
		} else {
			stored, err = m.transcriptStore.UpdateMessage(ctx, sessionID, messageID, merged)
		}
	} else {
		stored, err = m.transcriptStore.UpdateMessage(ctx, sessionID, messageID, merged)
	}
	if err != nil {
		return err
	}
	m.PublishPatch(ctx, sessionID, stored)
	return nil
}
