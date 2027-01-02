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

// AppendOnce appends a message whose ID names what it carries, in one
// transaction with commit if there is one. Appending it again succeeds if the
// chat holds that same message, and is refused if it holds another one under
// the ID.
func (m *Service) AppendOnce(ctx context.Context, sessionID string, msg api.Message, commit func(*sql.Tx) error) error {
	var err error
	if commit == nil {
		err = m.Append(ctx, sessionID, msg)
	} else {
		err = m.AppendWith(ctx, sessionID, commit, msg)
	}
	if !errors.Is(err, store.ErrDuplicateMessageID) {
		return err
	}
	stored, readErr := m.transcriptStore.GetMessage(ctx, sessionID, msg.ID)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if stored.Role != msg.Role || stored.Kind != msg.Kind || stored.HostSignalID != msg.HostSignalID ||
		stored.Content != m.ScreenSessionText(ctx, sessionID, msg.Content) {
		return fmt.Errorf("a different message is stored: %w", err)
	}
	return nil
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

// Update applies a patch to a stored message.
func (m *Service) Update(ctx context.Context, sessionID, messageID string, patch api.Message) error {
	return m.change(ctx, sessionID, messageID, applyPatch(messageID, patch), nil)
}

// StoreAnswer publishes the answer that ends the running turn. A guard that no
// longer holds leaves the message and the turn as they were.
func (m *Service) StoreAnswer(ctx context.Context, sessionID, messageID string, patch api.Message, guard *store.PromotionVersionGuard) error {
	return m.change(ctx, sessionID, messageID, applyPatch(messageID, patch), &answer{guard: guard})
}

// answer makes a change the one that ends the running turn.
type answer struct{ guard *store.PromotionVersionGuard }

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
func (m *Service) change(ctx context.Context, sessionID, messageID string, edit store.MessageChange, ends *answer) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) {
		return fmt.Errorf("session store not configured")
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
	if m.events != nil {
		m.events.FlushMessagePatches(ctx, sessionID)
	}
	var written api.Message
	var changed bool
	if ends != nil {
		written, changed, err = m.transcriptStore.StoreAnswer(ctx, sessionID, messageID, write, ends.guard)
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
