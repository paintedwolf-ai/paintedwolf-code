package transcript

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return m.appendMessages(ctx, sessionID, nil, msgs)
}

func (m *Service) AppendWorkerNotice(ctx context.Context, sessionID string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	rows := []api.Message{msg}
	if err := m.appendMessages(ctx, sessionID, &notice, rows); err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

func (m *Service) appendMessages(ctx context.Context, sessionID string, notice *api.WorkerResultRef, msgs []api.Message) error {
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
	if notice != nil {
		var saved api.Message
		if m.workflows != nil {
			saved, err = m.workflows.Transcript.StampAndAppendWorkerNotice(ctx, sessionID, stamped[0], *notice)
		} else {
			saved, err = m.transcriptStore.AppendWorkerNotice(ctx, sessionID, stamped[0], *notice)
		}
		if err != nil {
			return err
		}
		stamped[0] = saved
	} else {
		if m.workflows != nil {
			err = m.workflows.Transcript.StampAndAppendMessages(ctx, sessionID, stamped...)
		} else {
			err = m.transcriptStore.AppendMessages(ctx, sessionID, stamped...)
		}
		if err != nil {
			return err
		}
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

// Update applies a patch to a stored message.
func (m *Service) Update(ctx context.Context, sessionID, messageID string, patch api.Message) error {
	return m.change(ctx, sessionID, messageID, applyPatch(messageID, patch), nil)
}

// PromoteIfCurrent promotes a message to the transcript only if the durable
// worker parent generation and progress document version still match guard
// inside the same immediate SQLite write transaction.
func (m *Service) PromoteIfCurrent(ctx context.Context, sessionID, messageID string, patch api.Message, guard store.PromotionVersionGuard) error {
	return m.change(ctx, sessionID, messageID, applyPatch(messageID, patch), &guard)
}

func applyPatch(messageID string, patch api.Message) store.MessageChange {
	if patch.ID == "" {
		patch.ID = messageID
	}
	return func(msg *api.Message) (bool, error) {
		*msg = api.MergeMessagePatch(*msg, patch)
		return true, nil
	}
}

// change edits a stored message, screens it and tells observers. edit runs once
// on a preview and once on the row as the write transaction reads it.
func (m *Service) change(ctx context.Context, sessionID, messageID string, edit store.MessageChange, guard *store.PromotionVersionGuard) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) {
		return fmt.Errorf("session store not configured")
	}
	m.Streams.Flush(ctx, sessionID)
	if m.events != nil {
		m.events.FlushMessagePatches(ctx, sessionID)
	}
	preview, err := m.transcriptStore.GetMessage(ctx, sessionID, messageID)
	if err != nil {
		return err
	}
	previewed := preview
	if _, err := edit(&previewed); err != nil {
		return err
	}
	refs := m.changedReferences(ctx, sessionID, preview, previewed)
	screening := m.SecretContext(ctx, sessionID)
	write := func(msg *api.Message) (bool, error) {
		stored := *msg
		if changed, err := edit(msg); err != nil || !changed {
			return false, err
		}
		if referencesOutdated(stored, *msg) {
			msg.NavigationRefs = nil
			// The references name places in the previewed text and in no other.
			if messageNeedsNavigationRefs(*msg) && msg.Content == previewed.Content {
				msg.NavigationRefs = refs
			}
		}
		*msg = m.Screen(screening, *msg)
		if m.Outboxed() {
			*msg = m.Streams.StampMessage(sessionID, *msg)
		}
		return true, nil
	}
	var written api.Message
	var changed bool
	if guard != nil {
		written, changed, err = m.transcriptStore.PromoteMessageIfCurrent(ctx, sessionID, messageID, write, *guard)
	} else {
		written, changed, err = m.transcriptStore.ChangeMessage(ctx, sessionID, messageID, write)
	}
	if err != nil {
		return err
	}
	if changed {
		m.PublishPatch(ctx, sessionID, written)
	}
	return nil
}
