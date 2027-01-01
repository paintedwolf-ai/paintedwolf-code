package instructions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

// An empty return means no user message was appended.
func (m *Service) Apply(ctx context.Context, id string, in promptinput.Input) (string, error) {
	visibleContent := strings.TrimSpace(in.Text)
	userPrompt := in.UserInstruction()
	if err := m.deliverWaitEnds(ctx, id); err != nil {
		return "", err
	}
	empty := visibleContent == "" && len(in.ArtifactIDs) == 0 && len(in.ContentParts) == 0
	if err := m.deliverKicks(ctx, id, in.ShowsResults); err != nil {
		// What cannot be read stays owed. It keeps back only a turn that has
		// nothing else to act on.
		if empty && strings.TrimSpace(in.WorkerJobID) == "" || !errors.Is(err, owedresults.ErrUnread) {
			return "", err
		}
		slog.WarnContext(ctx, "a turn opens without results or notices that cannot be read", "session_id", id, "error", err)
	}
	if empty {
		// A worker's first round runs on the assignment its session was
		// created with; it still starts from a checkpoint.
		if strings.TrimSpace(in.WorkerJobID) != "" {
			m.turnStartCheckpoint(ctx, id)
		}
		return "", nil
	}
	if !in.IsHostTurn() {
		var err error
		if in.AuthorPersonID, err = m.transcript.PromptAuthor(ctx, in); err != nil {
			return "", err
		}
	}
	if in.Continuation {
		_, err := m.transcript.AppendContinuation(ctx, id, in, nil)
		return "", err
	}
	userMsg := api.Message{
		ID:        transcript.MessageID(in),
		Role:      api.MessageRoleUser,
		Content:   visibleContent,
		Origin:    api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
		AuthorPersonID: in.AuthorPersonID,
		ContentParts:   append([]api.MessageContentPart(nil), in.ContentParts...),
		SourceContext:  in.SourceContext,
		ArtifactIDs:    append([]string(nil), in.ArtifactIDs...),
		CreatedAt:      time.Now().UTC(),
	}
	if in.WorkerAssignment {
		userMsg.Kind = api.MessageKindWorkerAssignment
	}
	if in.IsHostTurn() {
		userMsg.Origin = api.MessageOriginHost
		userMsg.Authority = api.ContentAuthoritySystem
		userMsg.Kind = in.HostSignal.Kind
		userMsg.HostSignalID = in.HostSignal.ID
		if in.HostSignal.TranscriptVisible {
			userMsg.Visibility = api.MessageVisibilityTranscript
		}
	}
	if in.HostSignal == nil && in.WorkerAssignment {
		userMsg.Kind = api.MessageKindWorkerAssignment
	}
	transcript.StampUserVisibility(&userMsg)
	m.ReviewCheckpoint(ctx, id, userMsg)
	// The rewind anchor precedes the user message.
	if err := m.captures.SealPromptCheckpoint(ctx, id, userMsg.ID); err != nil {
		return "", err
	}
	// The admission ID makes a replayed append idempotent.
	if err := m.appendShowing(ctx, id, userMsg, in.ShowsResults); err != nil {
		return "", err
	}
	if userPrompt != "" {
		if m.clearWatchFence != nil && promptinput.VisibleIntent(userMsg) {
			if err := m.clearWatchFence(ctx, id); err != nil {
				return "", err
			}
		}
		if err := m.BootstrapProgress(ctx, id, userMsg); err != nil {
			return "", err
		}
		m.resetBatch(ctx, id, userMsg)
		// Only visible user intent resolves pending feedback.
		if m.workflows != nil && promptinput.VisibleIntent(userMsg) {
			if err := m.workflows.Feedback.TryResolveUserFeedback(ctx, id, userMsg.ID, userMsg.AuthorPersonID, userPrompt); err != nil {
				return "", fmt.Errorf("resolve user feedback: %w", err)
			}
		}

		if m.gateRepeatLedger != nil && promptinput.VisibleIntent(userMsg) {
			// User intent resets per-turn repeat counts.
			m.gateRepeatLedger.NoteUserIntentBoundary(id)
		}
	}
	return userMsg.ID, nil
}
