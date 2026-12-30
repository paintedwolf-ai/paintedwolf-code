package promptsource

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolpresentation"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkflowReviews interface {
	RecordReviewToolResult(ctx context.Context, sessionID string, msg api.Message) error
}

type Projection struct {
	Events          *events.Publisher
	Rejections      *workeroutcomes.PeerRejectionFeed
	TranscriptStore Transcript
	TurnStore       Turns
	Stash           *toolpresentation.Stash
	Transcript      *transcript.Service
	Workflow        WorkflowAsks
	Reviews         WorkflowReviews
}

func (m *Projection) append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	if err := m.Transcript.Append(ctx, sessionID, msgs...); err != nil {
		return err
	}
	return m.recordReviews(ctx, sessionID, msgs)
}

func (m *Projection) appendShowingEnds(ctx context.Context, sessionID string, ends []api.ShownEnd, msgs ...api.Message) error {
	if err := m.Transcript.AppendWith(ctx, sessionID, func(tx *sql.Tx) error {
		return owedresults.CloseShownTx(ctx, tx, sessionID, msgs[0].ID, ends)
	}, msgs...); err != nil {
		return err
	}
	return m.recordReviews(ctx, sessionID, msgs)
}

func (m *Projection) recordReviews(ctx context.Context, sessionID string, msgs []api.Message) error {
	if m.Reviews == nil {
		return nil
	}
	for _, msg := range msgs {
		if err := m.Reviews.RecordReviewToolResult(ctx, sessionID, msg); err != nil {
			return err
		}
	}
	return nil
}

func (m *Projection) Build() promptloop.ProjectionDeps {
	deps := promptloop.ProjectionDeps{
		Events:                  m.Events,
		RedactMessageForStorage: m.Transcript.Redact,
		AppendMessages:          m.append,
		AppendShowingEnds:       m.appendShowingEnds,
		Streams:                 m.Transcript.Streams,
	}
	deps.OnToolReject = func(ctx context.Context, sessionID, toolCallID, code, content string, facts guidance.ToolResultFacts) {
		if m != nil && m.Stash != nil {
			m.Stash.Put(sessionID, toolCallID, code, content)
		}
		if m != nil {
			m.Rejections.RecordForChild(ctx, sessionID, code, content, facts)
		}
	}
	deps.AnnouncePendingToolAsk = func(ctx context.Context, sessionID string) {
		if m != nil && m.Workflow != nil {
			m.Workflow.AnnouncePendingAsk(ctx, sessionID)
		}
	}
	deps.UpdateMessage = func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
		if m == nil {
			return fmt.Errorf("session store not configured")
		}
		return m.Transcript.Update(ctx, sessionID, messageID, msg)
	}
	deps.PromoteMessageIfCurrent = func(ctx context.Context, sessionID, messageID string, msg api.Message, guard store.PromotionVersionGuard) error {
		if m == nil {
			return fmt.Errorf("session store not configured")
		}
		return m.Transcript.PromoteIfCurrent(ctx, sessionID, messageID, msg, guard)
	}

	deps.AdmitModelResponse = m.TurnStore.AdmitModelResponse
	deps.SettledModelOutputIteration = m.TurnStore.SettledModelOutputIteration
	deps.SettleModelOutput = func(ctx context.Context, out store.ModelOutput) (store.ModelOutput, error) {
		if m == nil || (m.TranscriptStore == nil || m.TurnStore == nil) {
			return store.ModelOutput{}, fmt.Errorf("session store not configured")
		}
		return m.TurnStore.SettleModelOutput(ctx, out)
	}
	deps.MarkModelOutputProjected = func(ctx context.Context, outputID string) error {
		if m == nil || (m.TranscriptStore == nil || m.TurnStore == nil) {
			return fmt.Errorf("session store not configured")
		}
		return m.TurnStore.MarkModelOutputProjected(ctx, outputID)
	}
	deps.CheckpointTurn = func(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpointJSON string) error {
		if m == nil || (m.TranscriptStore == nil || m.TurnStore == nil) {
			return fmt.Errorf("session store not configured")
		}
		return m.TurnStore.CheckpointTurn(ctx, turnID, attemptID, phase, checkpointJSON)
	}
	deps.TouchTurnProgress = func(ctx context.Context, turnID string) error {
		if m == nil || (m.TranscriptStore == nil || m.TurnStore == nil) {
			return fmt.Errorf("session store not configured")
		}
		return m.TurnStore.TouchTurnProgress(ctx, turnID)
	}
	deps.AppendDraftVersion = func(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error) {
		if m == nil {
			return 0, fmt.Errorf("session store not configured")
		}
		return m.TranscriptStore.AppendDraftVersion(ctx, sessionID, slotID, body, outcomeCode)
	}
	deps.CountDraftVersions = func(ctx context.Context, sessionID, slotID string) (int, error) {
		if m == nil {
			return 0, fmt.Errorf("session store not configured")
		}
		return m.TranscriptStore.CountDraftVersions(ctx, sessionID, slotID)
	}

	return deps
}
