package draftqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Submissions interface {
	ApplyModeAndQueuedPromptSubmissionInputs(
		ctx context.Context,
		sessionID string,
		mode *api.SessionMode,
		updates []store.PromptSubmissionInputUpdate,
	) (bool, error)
	CancelQueuedPromptSubmissionsInSession(ctx context.Context, sessionID string, ids []string) (bool, error)
	GetPromptSubmission(ctx context.Context, id string) (*store.PromptSubmission, error)
	OpenedReceipts(ctx context.Context, sessionID, submissionID string) ([]string, error)
	QueueHold(ctx context.Context, sessionID string) (store.QueueHoldState, error)
	ReleaseQueueForSend(
		ctx context.Context,
		sessionID string,
		mode *api.SessionMode,
		updates []store.PromptSubmissionInputUpdate,
	) (bool, error)
	SetQueueArranging(ctx context.Context, sessionID, clientID string, arranging bool) error
	SetQueueHold(ctx context.Context, sessionID string, hold bool) error
	UpdateQueuedPromptSubmissionInputs(
		ctx context.Context,
		updates []store.PromptSubmissionInputUpdate,
	) (bool, error)
}
type Service struct {
	sessionStore    Sessions
	submissionStore Submissions
	queue           *queue.Store
	publisher       *events.Publisher
	publishState    func(context.Context, string)
}

func New(sessionStore Sessions, submissionStore Submissions, queue *queue.Store, publishState func(context.Context, string)) *Service {
	return &Service{sessionStore: sessionStore, submissionStore: submissionStore, queue: queue, publishState: publishState}
}
func (s *Service) SetPublisher(publisher *events.Publisher) { s.publisher = publisher }
func (s *Service) Publish(ctx context.Context, sessionID string, revision uint64) {
	if s.publisher != nil {
		s.publisher.PublishQueue(ctx, sessionID, revision)
	}
}

// WaitsAsDraft reports whether a waiting prompt belongs in the editable draft.
// One that opened a turn, whose message is stored, or that carries more than
// text cannot be edited, linked, or removed there.
func (m *Service) WaitsAsDraft(ctx context.Context, row *store.PromptSubmission) (bool, error) {
	if !promptinput.JournalRidesQueue(row.InputJSON) {
		return false, nil
	}
	opened, err := m.submissionStore.OpenedReceipts(ctx, row.SessionID, row.ID)
	return len(opened) == 0, err
}

// Snapshot returns the session's current next-turn draft.
func (m *Service) Snapshot(id string) api.QueueDraft {
	if m == nil || m.queue == nil {
		return api.QueueDraft{QueueItems: []api.QueueItem{}}
	}
	return m.queue.Snapshot(id)
}

// Reorder rearranges the draft to match orderedIDs.
func (m *Service) Reorder(ctx context.Context, id string, expectedRevision uint64, orderedIDs []string) (api.QueueDraft, error) {
	draft, err := m.queue.Reorder(id, expectedRevision, orderedIDs)
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
	}
	return draft, err
}

// Link groups the given items to drain as one coalesced turn.
func (m *Service) Link(ctx context.Context, id string, expectedRevision uint64, ids []string) (api.QueueDraft, error) {
	draft, err := m.queue.Link(id, expectedRevision, ids)
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
	}
	return draft, err
}

// Unlink ungroups the given items.
func (m *Service) Unlink(ctx context.Context, id string, expectedRevision uint64, ids []string) (api.QueueDraft, error) {
	draft, err := m.queue.Unlink(id, expectedRevision, ids)
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
	}
	return draft, err
}

// Remove drops items and resolves their admission receipts. The store
// transaction checks whether any queued prompt remains for the session and
// releases the stored pause only if none does; memory takes over that answer.
func (m *Service) Remove(ctx context.Context, id string, expectedRevision uint64, itemIDs []string) (api.QueueDraft, error) {
	draft, err := m.queue.Remove(id, expectedRevision, itemIDs, func() (bool, error) {
		if m == nil || m.submissionStore == nil {
			return false, nil
		}
		return m.submissionStore.CancelQueuedPromptSubmissionsInSession(context.WithoutCancel(ctx), id, itemIDs)
	})
	if err != nil {
		return draft, err
	}
	m.Publish(ctx, id, draft.Revision)
	m.publishState(context.WithoutCancel(ctx), id)
	return draft, nil
}

// UpdateText updates the draft and its admission receipt atomically.
func (m *Service) UpdateText(ctx context.Context, id string, expectedRevision uint64, itemID, text string) (api.QueueDraft, error) {
	draft, err := m.queue.UpdateText(id, expectedRevision, itemID, text, func() error {
		return m.updateQueuedSubmissionText(context.WithoutCancel(ctx), itemID, text)
	})
	if err != nil {
		return draft, err
	}
	m.Publish(ctx, id, draft.Revision)
	return draft, nil
}

// updateQueuedSubmissionText re-encodes one queued receipt's input with the edited prose.
func (m *Service) updateQueuedSubmissionText(ctx context.Context, submissionID, text string) error {
	if m == nil || m.submissionStore == nil {
		return nil
	}
	row, err := m.submissionStore.GetPromptSubmission(ctx, submissionID)
	if err != nil {
		if errors.Is(err, store.ErrPromptSubmissionNotFound) {
			return nil
		}
		return fmt.Errorf("read queued prompt receipt for inline edit: %w", err)
	}
	var in promptinput.Input
	if err := in.ReadJournal(row.InputJSON); err != nil {
		return fmt.Errorf("decode queued prompt receipt input: %w", err)
	}
	in.Text = text
	raw, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode queued prompt receipt input: %w", err)
	}
	updated, err := m.submissionStore.UpdateQueuedPromptSubmissionInputs(ctx, []store.PromptSubmissionInputUpdate{{
		ID: submissionID, InputJSON: string(raw),
	}})
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("queued prompt submission %s is no longer editable", submissionID)
	}
	return nil
}

// SetHold toggles the stored drain-hold flag.
func (m *Service) SetHold(ctx context.Context, id string, expectedRevision uint64, hold bool) (api.QueueDraft, error) {
	draft, err := m.queue.SetHold(id, expectedRevision, hold, func() error {
		return m.submissionStore.SetQueueHold(context.WithoutCancel(ctx), id, hold)
	})
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
		m.publishState(context.WithoutCancel(ctx), id)
	}
	return draft, err
}

// SetTransientHold toggles one window's stored arranging hold without touching
// an explicit pause or another window's hold.
func (m *Service) SetTransientHold(ctx context.Context, id, clientID string, hold bool) (api.QueueDraft, error) {
	draft, err := m.queue.SetTransientHold(id, clientID, hold, func() error {
		return m.submissionStore.SetQueueArranging(context.WithoutCancel(ctx), id, clientID, hold)
	})
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
		m.publishState(context.WithoutCancel(ctx), id)
	}
	return draft, err
}

// FireNow moves the given items to the front of the draft (run next).
func (m *Service) FireNow(ctx context.Context, id string, expectedRevision uint64, ids []string) (api.QueueDraft, error) {
	return m.FireNowWithMode(ctx, id, expectedRevision, ids, nil)
}

// FireNowWithMode moves items to the front and applies an optional mode upgrade atomically.
func (m *Service) FireNowWithMode(ctx context.Context, id string, expectedRevision uint64, ids []string, mode *api.SessionMode) (api.QueueDraft, error) {
	draft, err := m.queue.MoveFront(id, expectedRevision, ids, func() error {
		if mode == nil {
			return nil
		}
		_, applyErr := m.submissionStore.ApplyModeAndQueuedPromptSubmissionInputs(context.WithoutCancel(ctx), id, mode, nil)
		return applyErr
	})
	if err == nil {
		m.Publish(ctx, id, draft.Revision)
	}
	return draft, err
}

// Send reserves the head group for the active turn's next boundary.
func (m *Service) Send(ctx context.Context, id string, expectedRevision uint64) (api.QueueDraft, error) {
	return m.SendWithMode(ctx, id, expectedRevision, nil)
}

// SendWithMode reserves the head group and applies an optional mode upgrade atomically.
func (m *Service) SendWithMode(ctx context.Context, id string, expectedRevision uint64, mode *api.SessionMode) (api.QueueDraft, error) {
	sess, err := m.sessionStore.Get(ctx, id)
	if err != nil {
		return m.Snapshot(id), err
	}
	draft, err := m.queue.RequestSend(id, expectedRevision, func(items []api.QueueItem) error {
		sendCtx := context.WithoutCancel(ctx)
		var updates []store.PromptSubmissionInputUpdate
		if sess.Status == api.SessionStatusBusy {
			var prepErr error
			updates, prepErr = m.continuationUpdates(sendCtx, items, true)
			if prepErr != nil {
				return prepErr
			}
		}
		updated, sendErr := m.submissionStore.ReleaseQueueForSend(sendCtx, id, mode, updates)
		if sendErr != nil {
			return sendErr
		}
		if !updated {
			return fmt.Errorf("queued send receipts are no longer editable")
		}
		return nil
	})
	if err != nil {
		return draft, err
	}
	m.Publish(ctx, id, draft.Revision)
	m.publishState(context.WithoutCancel(ctx), id)
	return draft, nil
}

// CancelSend returns an unclaimed reservation to the editable queue.
func (m *Service) CancelSend(ctx context.Context, id string, expectedRevision uint64) (api.QueueDraft, error) {
	draft, err := m.queue.CancelSend(id, expectedRevision, func(released []api.QueueItem) error {
		return m.setContinuation(context.WithoutCancel(ctx), released, false)
	})
	if err != nil {
		return draft, err
	}
	m.Publish(ctx, id, draft.Revision)
	m.publishState(context.WithoutCancel(ctx), id)
	return draft, nil
}

// TakeBack makes the prompts that a stopped session had begun to send, and those
// of a turn that never opened, ordinary drafts of the next turn.
func (m *Service) TakeBack(ctx context.Context, id string, unopened []string) error {
	bgCtx := context.WithoutCancel(ctx)
	draft, err := m.queue.TakeBack(id, unopened, func(begun []api.QueueItem) error {
		return m.setContinuation(bgCtx, begun, false)
	}, func() (queue.HoldState, error) {
		state, err := m.submissionStore.QueueHold(bgCtx, id)
		return queue.HoldState{Paused: state.Paused, ArrangingClients: state.ArrangingClients}, err
	})
	m.Publish(ctx, id, draft.Revision)
	return err
}

func (m *Service) setContinuation(ctx context.Context, items []api.QueueItem, continuation bool) error {
	updates, err := m.continuationUpdates(ctx, items, continuation)
	if err != nil {
		return err
	}
	updated, err := m.submissionStore.ApplyModeAndQueuedPromptSubmissionInputs(ctx, "", nil, updates)
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("queued send receipts are no longer editable")
	}
	return nil
}

func (m *Service) continuationUpdates(ctx context.Context, items []api.QueueItem, continuation bool) ([]store.PromptSubmissionInputUpdate, error) {
	updates := make([]store.PromptSubmissionInputUpdate, 0, len(items))
	for _, item := range items {
		row, err := m.submissionStore.GetPromptSubmission(ctx, item.ID)
		if err != nil {
			return nil, fmt.Errorf("read queued send receipt %s: %w", item.ID, err)
		}
		in, err := promptinput.FromSubmission(row)
		if err != nil {
			return nil, fmt.Errorf("decode queued send receipt %s: %w", item.ID, err)
		}
		in.Continuation = continuation
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("encode queued send receipt %s: %w", item.ID, err)
		}
		updates = append(updates, store.PromptSubmissionInputUpdate{ID: item.ID, InputJSON: string(raw)})
	}
	return updates, nil
}
