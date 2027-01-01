package transcript

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// Message reads one stored message, or store.ErrMessageNotFound.
func (m *Service) Message(ctx context.Context, sessionID, messageID string) (api.Message, error) {
	return m.transcriptStore.GetMessage(ctx, sessionID, messageID)
}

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
	stamped := m.Streams.StampMessages(id, page.Messages)
	origins, err := missingCallOrigins(ctx, m.transcriptStore, id, stamped)
	if err != nil {
		return page, err
	}
	summaries, err := missingWorkerSummaries(ctx, m.transcriptStore, id, stamped)
	if err != nil {
		return page, err
	}
	page.Messages = messageview.TranscriptMessagesWithContext(stamped, origins, summaries)
	page, err = messageview.BoundTranscriptPage(page, q.After != nil, func(ord int64) (string, error) {
		return store.MessagePages.Encode(pagecursor.Scope(id), store.MessagePosition{Ord: ord})
	})
	if err != nil {
		return page, err
	}
	return m.withPageTurnFacts(ctx, page)
}

// missingCallOrigins resolves the owning assistant message's origin for any
// tool result whose call sits on an earlier transcript page in one batched query.
func missingCallOrigins(ctx context.Context, transcript Transcript, sessionID string, msgs []api.Message) (map[string]api.MessageOrigin, error) {
	if transcript == nil {
		return nil, nil
	}
	missing := missingCallOwners(msgs)
	if len(missing) == 0 {
		return nil, nil
	}
	return transcript.MessageOrigins(ctx, sessionID, missing)
}

// missingCallOwners lists the assistant messages that own a result in msgs and
// are not in msgs themselves.
func missingCallOwners(msgs []api.Message) []string {
	present := make(map[string]bool)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleAssistant && msg.ID != "" {
			present[msg.ID] = true
		}
	}
	var missing []string
	seen := make(map[string]bool)
	for _, msg := range msgs {
		if msg.ToolResult == nil {
			continue
		}
		assistantID := msg.ToolResult.AssistantMessageID
		if assistantID == "" || present[assistantID] || seen[assistantID] {
			continue
		}
		seen[assistantID] = true
		missing = append(missing, assistantID)
	}
	return missing
}

// missingWorkerSummaries resolves the newest durable WorkerSummary and paired
// SourceContext for any dispatch tool result on the page via the bounded typed
// transcript store lookup so newer summaries on later pages always win over
// older in-page summaries.
func missingWorkerSummaries(ctx context.Context, transcript Transcript, sessionID string, msgs []api.Message) (map[string]messageview.WorkerSummaryProjection, error) {
	if transcript == nil {
		return nil, nil
	}
	jobIDs := missingSummaryJobs(msgs)
	if len(jobIDs) == 0 {
		return nil, nil
	}
	return transcript.LatestWorkerSummaries(ctx, sessionID, jobIDs)
}

// missingSummaryJobs lists the workers whose dispatch results in msgs carry no
// summary of their own.
func missingSummaryJobs(msgs []api.Message) []string {
	var jobIDs []string
	seen := make(map[string]bool)
	for _, msg := range msgs {
		if msg.ToolResult == nil || msg.ToolResult.Dispatch == nil || msg.WorkerSummary != nil {
			continue
		}
		jobID := strings.TrimSpace(msg.ToolResult.Dispatch.WorkerID)
		if jobID == "" || seen[jobID] {
			continue
		}
		seen[jobID] = true
		jobIDs = append(jobIDs, jobID)
	}
	return jobIDs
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
	page.TurnLoads = turnLoadsByOpening(loads)
	return page, nil
}

// TurnLoadsForPage projects the receipts of the turns a transcript page shows.
func (m *Service) TurnLoadsForPage(ctx context.Context, page api.SessionTranscriptPage) ([]api.TurnLoad, error) {
	out := []api.TurnLoad{}
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || len(page.Messages) == 0 {
		return out, nil
	}
	receipts, err := m.turnStore.ListTurnLoadReceiptsForTurns(ctx, openingMessageIDs(page.Messages))
	if err != nil {
		return nil, err
	}
	for _, r := range receipts {
		out = append(out, TurnLoadWire(r))
	}
	return out, nil
}

func turnLoadsByOpening(loads []api.TurnLoad) map[string][]api.TurnLoad {
	out := map[string][]api.TurnLoad{}
	for _, load := range loads {
		if load.OpeningMessageID != "" {
			out[load.OpeningMessageID] = append(out[load.OpeningMessageID], load)
		}
	}
	return out
}

func openingMessageIDs(msgs []api.Message) []string {
	ids := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser {
			ids = append(ids, msg.ID)
		}
	}
	return ids
}
