package promptloop

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

func incompleteReplyState(err error) string {
	var truncated *failure.ProviderOutputTruncatedError
	var interrupted *failure.ProviderResponseInterruptedError
	switch {
	case errors.As(err, &truncated):
		return "output_truncated"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &interrupted), errors.Is(err, ErrLLMTurnTimeout), errors.Is(err, context.DeadlineExceeded):
		return "interrupted"
	default:
		return ""
	}
}

// Archive screened visible text on a withdrawn draft. Pending-output repair and
// tool dispatch consume settled model outputs, so an incomplete stream never
// creates a settled output or carries pending calls into restart recovery.
func (l *modelTurn) withdrawIncompleteReply(ctx context.Context, sessionID string, st *promptLoopTurnState, message api.Message, completion *modelcall.Completion, state string) error {
	if l.Projection.Deps.UpdateMessage == nil {
		return fmt.Errorf("update message not configured")
	}
	message.Visibility = api.MessageVisibilityInternal
	message.Kind, message.DraftStatus = api.MessageKindDraft, api.DraftStatusWithdrawn
	message.Content = completion.Content
	data := "outcome: " + state
	if reason := strings.TrimSpace(completion.FinishReason); reason != "" {
		data += "\nfinish_reason: " + reason
	}
	message.ContentParts = []api.MessageContentPart{
		{Content: completion.Content, Origin: api.MessageOriginModel, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted},
		{Content: data, Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceIncompleteModelOutput},
	}
	if st != nil && st.usesCoordinatorDraftSlot(message.ID) {
		if err := l.Nudges.stampDraftVersionCount(ctx, sessionID, &message); err != nil {
			return err
		}
	}
	stored, _ := l.Projection.storageSafeMessage(ctx, message)
	if err := l.Projection.Deps.UpdateMessage(ctx, sessionID, message.ID, stored); err != nil {
		return err
	}
	if st != nil && st.usesCoordinatorDraftSlot(message.ID) {
		return l.Nudges.closeCoordinatorDraftSlot(ctx, sessionID, st, message.ID)
	}
	return nil
}
