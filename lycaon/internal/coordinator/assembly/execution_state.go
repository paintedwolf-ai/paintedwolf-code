package assembly

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *turnContextAssembler) appendExecutionState(ctx context.Context, sess *api.Session, coordinator bool, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, out []api.Message) []api.Message {
	if !coordinator || e.deps.Injects == nil {
		return out
	}
	state := e.surface.sessionState(ctx, sess)
	window := history
	if e.deps.ReadMessageWindow != nil {
		var err error
		window, err = inject.ReadExecutionStateWindow(ctx, e.deps.ReadMessageWindow, sess.ID)
		if err != nil {
			slog.WarnContext(ctx, "read execution state window", "session_id", sess.ID, "error", err)
			return out
		}
	}
	changes, err := inject.ReadPathChanges(ctx, e.deps.CallsChangingPaths, sess, window)
	if err != nil {
		slog.WarnContext(ctx, "read changes behind execution state", "session_id", sess.ID, "error", err)
	}
	message := inject.RenderExecutionStateMessage(ctx, e.deps.Injects, sess.ID, window, state.VerifyCommand, changes)
	if len(message.ContentParts) > 0 {
		out = append(out, message)
	}
	return out
}
