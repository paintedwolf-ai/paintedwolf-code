package promptloop

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

// reconcileMidTurnNoteRepairOnStart restores a pending repair target across
// restarts only when it belongs to the current user intent, its note has not
// already been published in history, and no subsequent assistant turn, newer
// carrier, or tool continuation occurred after the carrier. Otherwise it
// retires the target fail-closed.
func (l *PromptLoop) reconcileMidTurnNoteRepairOnStart(ctx context.Context, sess *api.Session, sessionID string, st *promptLoopTurnState) error {
	if l == nil || l.Closeout == nil || l.Closeout.Deps.MidTurnNoteRepairs == nil || sess == nil || sess.IsWorkerChild() || st == nil {
		return nil
	}
	pending, err := l.Closeout.Deps.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, sessionID)
	if err != nil {
		return err
	}
	if pending == nil {
		st.midTurnRepairPending = false
		return nil
	}
	noteID := api.MidTurnNoteID(pending.CarrierID)
	alreadyPublished := slices.ContainsFunc(st.history, func(msg api.Message) bool {
		return msg.ID == noteID
	})
	eligible := !alreadyPublished &&
		strings.TrimSpace(pending.IntentID) == currentUserIntentID(st.history) &&
		carrierStillLatestContinuation(st.history, pending.CarrierID)
	if !eligible {
		if err := l.Closeout.Deps.MidTurnNoteRepairs.RetirePendingMidTurnNoteRepair(ctx, sessionID); err != nil {
			return err
		}
		st.midTurnRepairPending = false
		return nil
	}
	st.midTurnRepairPending = true
	return nil
}

// carrierStillLatestContinuation reports whether carrierID is present in
// history and no later assistant turn, user message, or tool result for a
// different carrier occurred after it.
func carrierStillLatestContinuation(history []api.Message, carrierID string) bool {
	carrierID = strings.TrimSpace(carrierID)
	if carrierID == "" {
		return false
	}
	carrierIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ID == carrierID {
			carrierIdx = i
			break
		}
	}
	if carrierIdx < 0 {
		return false
	}
	for _, msg := range history[carrierIdx+1:] {
		if msg.Origin == api.MessageOriginHost {
			continue
		}
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.AssistantMessageID) == carrierID {
			continue
		}
		return false
	}
	return true
}

func (l *PromptLoop) retirePendingMidTurnNoteRepair(ctx context.Context, sessionID string, st *promptLoopTurnState) error {
	if l == nil || l.Batch == nil {
		return nil
	}
	return l.Batch.retirePendingMidTurnNoteRepair(ctx, sessionID, st)
}

// handleMidTurnNoteRepair intercepts [repair-note: ...] responses at the
// coordinator response boundary before closeout selection or tool dispatch.
// Ordinary responses (without the control form) retire any pending repair
// target fail-closed (without touching SQL when none is pending) and return
// handled=false so normal processing proceeds.
func (l *PromptLoop) handleMidTurnNoteRepair(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	completion *modelcall.Completion,
) (bool, promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	if l == nil || sess == nil || sess.IsWorkerChild() {
		return false, out, nil
	}
	ctrl := guidance.ParseMidTurnNoteRepairControl(assistantMsg.Content)
	if ctrl.Status == guidance.MidTurnNoteRepairNotControl {
		if err := l.retirePendingMidTurnNoteRepair(ctx, sessionID, st); err != nil {
			return true, out, err
		}
		return false, out, nil
	}
	if ctrl.Status == guidance.MidTurnNoteRepairMalformedControl {
		// Malformed reserved control header: block any accompanying tool calls,
		// do not close the turn, and do not exhaust any valid pending target.
		if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMsg.ID, guidance.MidTurnNoteRepairInvalidCode); err != nil {
			return true, out, err
		}
		l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteRepairInvalidCode, "malformed_control", st.history)
		out.continueLoop = true
		return true, out, nil
	}

	repo := l.Closeout.Deps.MidTurnNoteRepairs
	currentIntent := currentUserIntentID(st.history)
	if completion != nil && len(completion.ToolCalls) > 0 {
		return l.handleMixedMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, currentIntent, st, assistantMsg, ctrl)
	}
	if repo == nil {
		return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode, "")
	}
	rec, err := repo.GetMidTurnNoteRepairByToken(ctx, sessionID, ctrl.Token)
	if err != nil {
		return true, out, err
	}
	if rec == nil {
		return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode, "")
	}

	// Check duplicate accepted delivery FIRST using the durable body digest
	// before any live evidence lookup, keeping session and intent isolation intact.
	if rec.Status == store.MidTurnNoteRepairPublished {
		return l.handleDuplicatePublishedRepair(ctx, sess, sessionID, surfaceID, currentIntent, st, assistantMsg, rec, ctrl)
	}
	if rec.Status != store.MidTurnNoteRepairPending || strings.TrimSpace(rec.IntentID) != currentIntent {
		return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode, "")
	}

	val, evErr := l.validateMidTurnNoteRepairCandidate(ctx, sess, sessionID, st.history, rec, ctrl.Body)
	if evErr != nil {
		slog.WarnContext(ctx, "mid-turn note repair evidence unavailable", "session_id", sessionID, "error", evErr)
		if err := repo.ExhaustPendingMidTurnNoteRepair(ctx, sessionID, rec.Token); err != nil {
			return true, out, err
		}
		if st != nil {
			st.midTurnRepairPending = false
		}
		return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairInvalidCode, "evidence_unavailable")
	}
	if !val.Valid {
		if err := repo.ExhaustPendingMidTurnNoteRepair(ctx, sessionID, rec.Token); err != nil {
			return true, out, err
		}
		if st != nil {
			st.midTurnRepairPending = false
		}
		return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairInvalidCode, val.Reason)
	}

	return l.publishValidatedMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, currentIntent, st, assistantMsg, rec, ctrl, val)
}

func (l *PromptLoop) handleMixedMidTurnNoteRepair(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID, currentIntent string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	ctrl guidance.MidTurnNoteRepairControl,
) (bool, promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	// Scope invalidation strictly to the addressed eligible (sessionID, intentID, token)
	// so a stale mixed response referencing an older token cannot consume a newer pending target.
	if repo := l.Closeout.Deps.MidTurnNoteRepairs; repo != nil {
		rec, err := repo.GetMidTurnNoteRepairByToken(ctx, sessionID, ctrl.Token)
		if err != nil {
			return true, out, err
		}
		if rec != nil && rec.Status == store.MidTurnNoteRepairPending && strings.TrimSpace(rec.IntentID) == currentIntent {
			if err := repo.ExhaustPendingMidTurnNoteRepair(ctx, sessionID, rec.Token); err != nil {
				return true, out, err
			}
			if st != nil {
				st.midTurnRepairPending = false
			}
		}
	}
	return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairInvalidCode, "mixed_tool_calls")
}

func (l *PromptLoop) publishValidatedMidTurnNoteRepair(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID, currentIntent string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	rec *store.MidTurnNoteRepair,
	ctrl guidance.MidTurnNoteRepairControl,
	val guidance.MidTurnNoteRepairValidation,
) (bool, promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	repo := l.Closeout.Deps.MidTurnNoteRepairs
	var areas projectroot.SessionAreas
	if l.Closeout != nil && l.Closeout.Model != nil && l.Closeout.Model.Deps.SessionAreasFor != nil {
		areas = l.Closeout.Model.Deps.SessionAreasFor(ctx, sessionID)
	}
	note := api.Message{
		ID:            api.MidTurnNoteID(rec.CarrierID),
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindAgentNote,
		NoteCarrierID: rec.CarrierID,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       val.Content,
		Grounding:     val.Grounding,
		ArtifactIDs:   val.ArtifactIDs,
		SourceContext: sourceref.MentionedWithAreas(modelSourceContext(st), val.Content, areas),
	}
	var lastTS time.Time
	stampCommitOrderTS(&note, &lastTS)
	stored, transient := l.Projection.storageSafeMessage(ctx, note)
	acceptedBodySHA := guidance.NormalizeMidTurnNoteRepairBodyDigest(ctrl.Body)

	if err := repo.PublishMidTurnNoteRepairTx(ctx, sessionID, rec.Token, currentIntent, stored, val.ContentSHA256, acceptedBodySHA); err != nil {
		if errors.Is(err, store.ErrMidTurnNoteRepairNotPending) || errors.Is(err, store.ErrDuplicateMessageID) {
			latest, getErr := repo.GetMidTurnNoteRepairByToken(ctx, sessionID, ctrl.Token)
			if getErr != nil {
				return true, out, getErr
			}
			if latest != nil && latest.Status == store.MidTurnNoteRepairPublished &&
				strings.TrimSpace(latest.IntentID) == currentIntent &&
				latest.AcceptedBodySHA256 != "" && latest.AcceptedBodySHA256 == acceptedBodySHA {
				return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairPublishedCode, "")
			}
			return l.rejectMidTurnNoteRepair(ctx, sess, sessionID, surfaceID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode, "")
		}
		return true, out, err
	}

	if st != nil {
		st.midTurnRepairPending = false
	}
	if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMsg.ID, guidance.MidTurnNoteRepairPublishedCode); err != nil {
		return true, out, err
	}
	st.history = foldStorageSafeMessages(st.history, []api.Message{stored}, []*api.Message{transient}, st)
	l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteRepairPublishedCode, "", st.history)
	out.continueLoop = true
	return true, out, nil
}

func (l *PromptLoop) rejectMidTurnNoteRepair(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	assistantMessageID, code, reason string,
) (bool, promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMessageID, code); err != nil {
		return true, out, err
	}
	l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, code, reason, st.history)
	out.continueLoop = true
	return true, out, nil
}

func (l *PromptLoop) handleDuplicatePublishedRepair(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID, currentIntent string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	rec *store.MidTurnNoteRepair,
	ctrl guidance.MidTurnNoteRepairControl,
) (bool, promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	if strings.TrimSpace(rec.IntentID) != currentIntent {
		if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode); err != nil {
			return true, out, err
		}
		l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteRepairStaleCode, "", st.history)
		out.continueLoop = true
		return true, out, nil
	}
	bodySHA := guidance.NormalizeMidTurnNoteRepairBodyDigest(ctrl.Body)
	if rec.AcceptedBodySHA256 != "" && bodySHA == rec.AcceptedBodySHA256 {
		if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMsg.ID, guidance.MidTurnNoteRepairPublishedCode); err != nil {
			return true, out, err
		}
		l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteRepairPublishedCode, "", st.history)
		out.continueLoop = true
		return true, out, nil
	}
	if err := l.retractMidTurnRepairTurn(ctx, sessionID, st, assistantMsg.ID, guidance.MidTurnNoteRepairStaleCode); err != nil {
		return true, out, err
	}
	l.notifyMidTurnRepairOutcome(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteRepairStaleCode, "", st.history)
	out.continueLoop = true
	return true, out, nil
}

func (l *PromptLoop) validateMidTurnNoteRepairCandidate(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	rec *store.MidTurnNoteRepair,
	candidateBody string,
) (guidance.MidTurnNoteRepairValidation, error) {
	liveEv, err := guidance.MidTurnEvidence(ctx, l.Closeout.Deps.EvidenceLedger, sessionID, history)
	if err != nil {
		return guidance.MidTurnNoteRepairValidation{}, err
	}
	boundary, err := guidance.ParseMidTurnEvidenceBoundary(rec.EvidenceBoundaryJSON)
	if err != nil {
		return guidance.MidTurnNoteRepairValidation{}, err
	}
	return guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
		OriginalText:    rec.ScreenedDraftText,
		CandidateBody:   candidateBody,
		Roots:           l.Context.citationRoots(ctx, sess),
		SurfaceID:       rec.SurfaceID,
		LiveEvidence:    liveEv,
		LivePresentable: guidance.SessionPresentableArtifactIDs(history),
		Boundary:        boundary,
	}), nil
}

func (l *PromptLoop) retractMidTurnRepairTurn(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	assistantMessageID, code string,
) error {
	if st == nil {
		return nil
	}
	if l.Projection.Deps.AppendDraftVersion != nil {
		history, err := l.Tools.retractRejectedAssistantTurn(ctx, sessionID, st.history, assistantMessageID, st.draftSlotID, guidance.NewRefusal(code, ""))
		if err != nil {
			return err
		}
		st.history = history
	} else {
		if l.Projection.Deps.UpdateMessage != nil && strings.TrimSpace(assistantMessageID) != "" {
			body := ""
			for i := range st.history {
				if st.history[i].ID == assistantMessageID {
					body = st.history[i].Content
					break
				}
			}
			patch := newProvisionalAssistantMessage(api.Message{
				ID:          assistantMessageID,
				Content:     body,
				DraftStatus: api.DraftStatusRejected,
			})
			if err := l.Projection.Deps.UpdateMessage(ctx, sessionID, assistantMessageID, patch); err != nil {
				return err
			}
		}
		for i := len(st.history) - 1; i >= 0; i-- {
			if st.history[i].ID == assistantMessageID {
				st.history = append(append([]api.Message(nil), st.history[:i]...), st.history[i+1:]...)
				break
			}
		}
	}
	if st.lastAssistantID == assistantMessageID {
		st.lastAssistantID = ""
		st.lastAssistantContent = ""
	}
	return nil
}

func (l *PromptLoop) notifyMidTurnRepairOutcome(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID, code, reason string,
	history []api.Message,
) {
	if l == nil || l.Batch == nil {
		return
	}
	data := map[string]any{}
	if reason != "" {
		data["mid_turn_repair_reason"] = reason
	}
	if handles := guidance.IntentWindowHandles(history, midTurnHandleSample); len(handles) > 0 {
		data["observed_handles_sample"] = strings.Join(handles, ", ")
	}
	l.Batch.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteAudit{
		Code: code,
		Data: data,
	})
}
