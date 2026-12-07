package transcript

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) GetMessages(ctx context.Context, id string) ([]api.Message, error) {
	msgs, err := m.transcriptStore.GetMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.Streams.StampMessages(id, msgs), nil
}

// GetTranscriptPage returns one redacted transcript window.
func (m *Service) GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error) {
	if m.reconcile != nil {
		_ = m.reconcile.ReconcileOrphanedRuns(ctx, id)
	}
	page, err := m.transcriptStore.GetTranscriptPage(ctx, id, q)
	if err != nil {
		return page, err
	}
	m.recoverNoteHandles(ctx, id, page, q.WorkerID)
	stamped := m.Streams.StampMessages(id, page.Messages)
	page.Messages = messageview.TranscriptMessagesWithOrigins(stamped, m.missingCallOrigins(ctx, id, stamped))
	page, err = messageview.BoundTranscriptPage(page, q.After != nil, func(ord int64) (string, error) {
		return store.MessagePages.Encode(pagecursor.Scope(id), store.MessagePosition{Ord: ord})
	})
	if err != nil {
		return page, err
	}
	return m.withPageTurnFacts(ctx, page)
}

// missingCallOrigins resolves the owning assistant message's origin for any
// tool result whose call sits on an earlier transcript page.
func (m *Service) missingCallOrigins(ctx context.Context, sessionID string, msgs []api.Message) map[string]api.MessageOrigin {
	if m == nil || m.transcriptStore == nil || len(msgs) == 0 {
		return nil
	}
	present := make(map[string]bool)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleAssistant && msg.ID != "" {
			present[msg.ID] = true
		}
	}
	var extra map[string]api.MessageOrigin
	for _, msg := range msgs {
		if msg.ToolResult == nil {
			continue
		}
		assistantID := msg.ToolResult.AssistantMessageID
		if assistantID == "" || present[assistantID] {
			continue
		}
		if extra != nil {
			if _, seen := extra[assistantID]; seen {
				continue
			}
		}
		owner, err := m.transcriptStore.GetMessage(ctx, sessionID, assistantID)
		if err != nil || owner.Origin == "" {
			continue
		}
		if extra == nil {
			extra = make(map[string]api.MessageOrigin)
		}
		extra[assistantID] = owner.Origin
	}
	return extra
}

// Reopen a legacy note with its recorded carrier, including a pair split at
// the page edge. The ID relation authenticates the pair independently of order.
func (m *Service) recoverNoteHandles(ctx context.Context, sessionID string, page api.SessionTranscriptPage, workerID string) {
	var carriers map[string]api.Message
	for i, note := range page.Messages {
		if !guidance.MissingNoteHandle(note) {
			continue
		}
		if carriers == nil {
			carriers = make(map[string]api.Message)
			for _, msg := range page.Messages {
				if msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
					carriers[api.MidTurnNoteID(msg.ID)] = msg
				}
			}
		}
		carrier, ok := carriers[note.ID]
		if !ok && i == len(page.Messages)-1 && page.AfterCursor != "" {
			next, err := m.transcriptStore.GetTranscriptPage(ctx, sessionID, api.TranscriptPageQuery{After: &note.Ord, Limit: 1, WorkerID: workerID})
			if err == nil && len(next.Messages) == 1 {
				carrier = next.Messages[0]
			}
		}
		page.Messages[i].Content = guidance.ReplayNoteHandles(note, carrier)
	}
}

// withPageTurnFacts keeps the clocks and receipts of the turns the bounded page
// still opens.
func (m *Service) withPageTurnFacts(ctx context.Context, page api.SessionTranscriptPage) (api.SessionTranscriptPage, error) {
	opened := make(map[string]struct{}, len(page.Messages))
	for _, msg := range page.Messages {
		opened[msg.ID] = struct{}{}
	}
	for openingID := range page.TurnClocks {
		if _, ok := opened[openingID]; !ok {
			delete(page.TurnClocks, openingID)
		}
	}
	loads, err := m.TurnLoadsForPage(ctx, page)
	if err != nil {
		return page, err
	}
	page.TurnLoads = map[string][]api.TurnLoad{}
	for _, load := range loads {
		if load.OpeningMessageID != "" {
			page.TurnLoads[load.OpeningMessageID] = append(page.TurnLoads[load.OpeningMessageID], load)
		}
	}
	return page, nil
}

// TurnLoadsForPage projects the receipts of the turns a transcript page shows.
func (m *Service) TurnLoadsForPage(ctx context.Context, page api.SessionTranscriptPage) ([]api.TurnLoad, error) {
	out := []api.TurnLoad{}
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || len(page.Messages) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(page.Messages))
	for _, msg := range page.Messages {
		if msg.Role == api.MessageRoleUser {
			ids = append(ids, msg.ID)
		}
	}
	receipts, err := m.turnStore.ListTurnLoadReceiptsForTurns(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range receipts {
		out = append(out, TurnLoadWire(r))
	}
	return out, nil
}
