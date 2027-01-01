package promptloop

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// repairsRetained reports whether text beside tool calls holds directives for the kept
// report.
func (l *turnCloseout) repairsRetained(ctx context.Context, sess *api.Session, surfaceID, text string) bool {
	if l == nil || l.Deps.CloseoutStallState == nil || sess == nil || sess.IsWorkerChild() || !surface.SurfaceDeliversReport(surfaceID) {
		return false
	}
	retained := l.Deps.CloseoutStallState(ctx, sess.ID)
	if !retained.Active || !retained.CitationRepair {
		return false
	}
	_, directives := guidance.SplitRepairDirectives(text)
	return len(directives) > 0
}

// settleRepairBesideTools reads the carrier's directives once its tools have settled,
// so that what they observed counts. Every settled batch passes here: ended and endErr
// are what the batch alone decides, and only a delivered report overrides them. A batch
// that never started ends its run, so its directives stay unread and the report kept.
func (l *PromptLoop) settleRepairBesideTools(ctx context.Context, sess *api.Session, sessionID, surfaceID string, st *promptLoopTurnState, carrier api.Message, lastTurn bool, ended promptLoopAssistantTurnResult, endErr error) (promptLoopAssistantTurnResult, error) {
	var repeated *RepeatedInvalidToolCallError
	if endErr != nil && !errors.As(endErr, &repeated) {
		return ended, endErr
	}
	if batchNeverStarted(st.history, carrier.ID) {
		return ended, endErr
	}
	if !l.Closeout.repairsRetained(ctx, sess, surfaceID, carrier.Content) {
		// A call of this batch had effects, which retired the report.
		stored, _ := l.Projection.storageSafeMessage(ctx, carrier)
		_, directives := guidance.SplitRepairDirectives(stored.Content)
		l.Batch.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteAudit{
			RepairMoot: true, Code: policycode.MidTurnNoteInvalidSyntax.String(), Data: guidance.OffenderHintData(directives),
		})
		return ended, endErr
	}
	st.closeCoordinatorDraftSlot(carrier.ID)
	lastID, lastContent := st.lastAssistantID, st.lastAssistantContent
	repaired, err := l.applyRepairBesideTools(ctx, sess, sessionID, surfaceID, st, carrier, lastTurn)
	batchEnds := ended.breakLoop || endErr != nil
	if !batchEnds || (err != nil && !errors.Is(err, guidance.ErrCloseoutStopped)) || (err == nil && st.proseFinishDelivered) {
		return repaired, err
	}
	// The report is still open and its row withdrawn, so the run ends on the carrier.
	// An exhausted repair does not settle a run that its batch left waiting.
	st.lastAssistantID, st.lastAssistantContent = lastID, lastContent
	return ended, endErr
}

func (l *PromptLoop) applyRepairBesideTools(ctx context.Context, sess *api.Session, sessionID, surfaceID string, st *promptLoopTurnState, carrier api.Message, lastTurn bool) (out promptLoopAssistantTurnResult, err error) {
	read, err := l.Closeout.readCloseoutDraft(ctx, sess, surfaceID, st, st.history, carrier)
	if err != nil {
		return out, err
	}
	// The carrier keeps its calls, so the report is a row of its own.
	report, err := l.Projection.appendMessage(ctx, sessionID, newProvisionalAssistantMessage(api.Message{
		ID: uuid.NewString(), Origin: api.MessageOriginModel, Content: read.Draft.Synthesis, DraftStatus: api.DraftStatusLive,
	}))
	if err != nil {
		return out, err
	}
	st.history = append(st.history, report)
	st.lastAssistantID, st.lastAssistantContent = report.ID, report.Content
	refused := false
	st.history, _, refused, err = l.Tools.tryRejectNoToolTurn(ctx, sess, st.history, report.Content, read.Draft, surfaceID, st.turnTools, sessionID, report.ID, st, true, nil)
	if err != nil {
		return out, err
	}
	if refused {
		out.continueLoop = true
		return out, nil
	}
	st.closeoutRetry.noFurtherTurn = lastTurn
	return l.Closeout.applyAcceptedCloseoutReport(ctx, sess, sessionID, surfaceID, st, report, read)
}
