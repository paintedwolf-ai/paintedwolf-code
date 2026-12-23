package transcript

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return m.appendMessages(ctx, sessionID, msgs, func(stamped []api.Message) error {
		if m.workflows != nil {
			return m.workflows.Transcript.StampAndAppendMessages(ctx, sessionID, stamped...)
		}
		return m.transcriptStore.AppendMessages(ctx, sessionID, stamped...)
	})
}

// AppendSettledResult stores one tool result and settles its call in the same
// transaction: either both are durable or neither is.
func (m *Service) AppendSettledResult(ctx context.Context, sessionID string, msg api.Message, settle func(*sql.Tx) error) (api.Message, error) {
	if settle == nil {
		return api.Message{}, fmt.Errorf("result settlement required")
	}
	rows := []api.Message{msg}
	err := m.appendMessages(ctx, sessionID, rows, func(stamped []api.Message) error {
		if m.workflows != nil {
			return m.workflows.Transcript.StampAndAppendSettledResult(ctx, sessionID, stamped, settle)
		}
		return m.transcriptStore.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) {
			return stamped, settle(tx)
		})
	})
	if err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

func (m *Service) AppendWorkerNotice(ctx context.Context, sessionID string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	rows := []api.Message{msg}
	err := m.appendMessages(ctx, sessionID, rows, func(stamped []api.Message) error {
		var saved api.Message
		var err error
		if m.workflows != nil {
			saved, err = m.workflows.Transcript.StampAndAppendWorkerNotice(ctx, sessionID, stamped[0], notice)
		} else {
			saved, err = m.transcriptStore.AppendWorkerNotice(ctx, sessionID, stamped[0], notice)
		}
		if err != nil {
			return err
		}
		stamped[0] = saved
		return nil
	})
	if err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

// appendMessages prepares msgs, stores them with write, and tells observers
// once they are durable.
func (m *Service) appendMessages(ctx context.Context, sessionID string, msgs []api.Message, write func(stamped []api.Message) error) error {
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
	if err := write(stamped); err != nil {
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
