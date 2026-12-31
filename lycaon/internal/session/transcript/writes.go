package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return m.append(ctx, sessionID, msgs, func(stamped []api.Message) error {
		return m.transcriptStore.AppendMessages(ctx, sessionID, stamped...)
	})
}

// AppendWith appends msgs in one transaction with commit; an error from commit
// writes neither.
func (m *Service) AppendWith(ctx context.Context, sessionID string, commit func(*sql.Tx) error, msgs ...api.Message) error {
	return m.append(ctx, sessionID, msgs, func(stamped []api.Message) error {
		return m.transcriptStore.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) {
			return stamped, commit(tx)
		})
	})
}

// AppendOnce appends a message whose ID names what it carries. Appending it
// again succeeds if the chat holds that same message, and is refused if it
// holds another one under the ID.
func (m *Service) AppendOnce(ctx context.Context, sessionID string, msg api.Message) error {
	err := m.Append(ctx, sessionID, msg)
	if !errors.Is(err, store.ErrDuplicateMessageID) {
		return err
	}
	stored, readErr := m.transcriptStore.GetMessage(ctx, sessionID, msg.ID)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if stored.Role != msg.Role || !sameAppendOnceKind(msg.Role, stored.Kind, msg.Kind) || stored.HostSignalID != msg.HostSignalID ||
		stored.Content != m.ScreenSessionText(ctx, sessionID, msg.Content) {
		return fmt.Errorf("a different message is stored: %w", err)
	}
	return nil
}

func sameAppendOnceKind(role api.MessageRole, stored, incoming api.MessageKind) bool {
	if stored == incoming {
		return true
	}
	if role != api.MessageRoleUser {
		return false
	}
	return (stored == "" && incoming == api.MessageKindUserContinuation) ||
		(stored == api.MessageKindUserContinuation && incoming == "")
}

func (m *Service) AppendWorkerNotice(ctx context.Context, sessionID string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	rows := []api.Message{msg}
	err := m.append(ctx, sessionID, rows, func(stamped []api.Message) (err error) {
		stamped[0], err = m.transcriptStore.AppendWorkerNotice(ctx, sessionID, stamped[0], notice)
		return err
	})
	if err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

func (m *Service) append(ctx context.Context, sessionID string, msgs []api.Message, write func([]api.Message) error) error {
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
	if err := write(stamped); err != nil {
		return err
	}
	copy(msgs, stamped)
	m.PublishAppends(ctx, sessionID, stamped...)
	m.applyHeldProgramEffects(ctx, sessionID, stamped)
	return nil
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
