package promptloop

import (
	"context"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// repairsRetained reports whether text beside tool calls repairs the kept report. Such
// text is an answer to the repair request, not an update for the user.
func (l *turnCloseout) repairsRetained(ctx context.Context, sess *api.Session, surfaceID, text string) bool {
	if l == nil || l.Deps.CloseoutStallState == nil || sess == nil || sess.IsWorkerChild() || !surface.SurfaceDeliversReport(surfaceID) {
		return false
	}
	retained := l.Deps.CloseoutStallState(ctx, sess.ID)
	return retained.Active && retained.CitationRepair && guidance.HasRepairDirective(text)
}

// applyRepairBesideTools reads the carrier's directives once its tools have settled, so
// that what they observed counts. A tool with effects has retired the report by then,
// and applied is false.
func (l *PromptLoop) applyRepairBesideTools(ctx context.Context, sess *api.Session, sessionID, surfaceID string, st *promptLoopTurnState, carrier api.Message, lastTurn bool) (out promptLoopAssistantTurnResult, applied bool, err error) {
	if !l.Closeout.repairsRetained(ctx, sess, surfaceID, carrier.Content) {
		return out, false, nil
	}
	read, err := l.Closeout.readCloseoutDraft(ctx, sess, surfaceID, st, st.history, carrier)
	if err != nil {
		return out, false, err
	}
	// The carrier keeps its calls, so the report is a row of its own.
	report, err := l.Projection.appendMessage(ctx, sessionID, newProvisionalAssistantMessage(api.Message{
		ID: uuid.NewString(), Origin: api.MessageOriginModel, Content: read.Draft.Synthesis, DraftStatus: api.DraftStatusLive,
	}))
	if err != nil {
		return out, false, err
	}
	st.history = append(st.history, report)
	st.lastAssistantID, st.lastAssistantContent = report.ID, report.Content
	refused := false
	st.history, _, refused, err = l.Tools.tryRejectNoToolTurn(ctx, sess, st.history, report.Content, read.Draft, surfaceID, st.turnTools, sessionID, report.ID, st, true, nil)
	if err != nil {
		return out, false, err
	}
	if refused {
		out.continueLoop = true
		return out, true, nil
	}
	st.closeoutRetry.noFurtherTurn = lastTurn
	out, err = l.Closeout.applyAcceptedCloseoutReport(ctx, sess, sessionID, surfaceID, st, report, read)
	return out, true, err
}
