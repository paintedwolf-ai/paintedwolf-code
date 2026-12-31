package promptloop

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	midTurnHostProgressKick = "coordinator-mid-turn-host-progress"
	midTurnHandleSample     = 6
)

// publishMidTurnText decides the fate of a carrier's text before its first tool
// runs. It never stops the tools: only a storage failure on a note it means to
// publish ends the batch, because claiming publication would be false.
func (l *toolBatch) publishMidTurnText(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	carrierID, surfaceID string,
	toolCalls []api.ToolCall,
	lastToolTS *time.Time,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	carrierID = strings.TrimSpace(carrierID)
	if sess == nil || sess.IsWorkerChild() || carrierID == "" || !surface.PublishesMidTurnText(surfaceID) {
		return history, nil
	}
	res := l.auditCarrierWithBoundary(ctx, sess, sessionID, history, carrierID, surfaceID)
	audit := res.audit
	if audit.Outcome == guidance.MidTurnPublish {
		note := api.Message{
			ID: api.MidTurnNoteID(carrierID), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, NoteCarrierID: carrierID,
			Visibility: api.MessageVisibilityTranscript, Content: audit.Content,
			Grounding: audit.Grounding, ArtifactIDs: audit.ArtifactIDs,
			SourceContext: l.Closeout.midTurnNoteSourceContext(ctx, sessionID, audit.Content, st),
		}
		var err error
		if history, err = l.commitMidTurnNote(ctx, sessionID, history, note, lastToolTS, st); err != nil {
			return history, err
		}
		if err := l.retirePendingMidTurnNoteRepair(ctx, sessionID, st); err != nil {
			return history, err
		}
	}
	if audit.Outcome == guidance.MidTurnWithhold && guidance.MidTurnNoteChargesFriction(audit.Code) && l.Closeout.Deps.RecordGroundingFriction != nil {
		_, _ = l.Closeout.Deps.RecordGroundingFriction(ctx, sessionID)
	}
	hasWait := slices.ContainsFunc(toolCalls, func(call api.ToolCall) bool { return call.Name == toolcontract.ToolWait })
	waitVis := guard.DeriveWaitVisibility(history)
	if hasWait && waitVis.NeedsFallback() {
		if err := l.retirePendingMidTurnNoteRepair(ctx, sessionID, st); err != nil {
			return history, err
		}
		return l.settleExhaustedVisibility(ctx, sess, sessionID, history, carrierID, surfaceID, lastToolTS, st)
	}
	if audit.Outcome == guidance.MidTurnWithhold {
		if audit.Code == policycode.MidTurnNoteHandleUnground.String() {
			var reach toolreach.Request
			if st != nil {
				reach = st.requestReach()
			}
			roots := l.Context.citationRoots(ctx, sess)
			audit.Data = attachUncreditedCitationFacts(sessionID, currentUserTurn(sess, history), audit.Offenders, reach, roots.VisibleRootIDs(), audit.Data)
		}
		if audit.Code == policycode.MidTurnNoteUngrounded.String() && !(hasWait && waitVis.Pending()) {
			l.recordPendingMidTurnNoteRepair(ctx, sessionID, history, carrierID, surfaceID, res, &audit, st)
		}
		l.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, audit)
	}
	return history, nil
}

func modelSourceContext(st *promptLoopTurnState) *api.SourceContext {
	if st == nil {
		return nil
	}
	return st.output.sourceContext
}

// midTurnNoteSourceContext binds mentioned paths (including session areas when
// the optional model resolver is present) onto the note's source context.
func (c *turnCloseout) midTurnNoteSourceContext(ctx context.Context, sessionID, content string, st *promptLoopTurnState) *api.SourceContext {
	var areas projectroot.SessionAreas
	if c != nil && c.Model != nil && c.Model.Deps.SessionAreasFor != nil {
		areas = c.Model.Deps.SessionAreasFor(ctx, sessionID)
	}
	return sourceref.MentionedWithAreas(modelSourceContext(st), content, areas)
}

type midTurnCarrierAudit struct {
	audit        guidance.MidTurnNoteAudit
	screenedText string
	evidence     guidance.CloseoutEvidence
	presentable  []string
}

// auditCarrierWithBoundary returns both the audit decision and the pre-dispatch
// screened text and evidence snapshot for optional citation-only repair.
func (l *toolBatch) auditCarrierWithBoundary(ctx context.Context, sess *api.Session, sessionID string, history []api.Message, carrierID, surfaceID string) midTurnCarrierAudit {
	noteID := api.MidTurnNoteID(carrierID)
	text := ""
	for _, msg := range history {
		if msg.ID == noteID {
			return midTurnCarrierAudit{audit: guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnSilent}}
		}
		if msg.ID == carrierID {
			// History may hold the raw overlay of a redacted carrier.
			screened, _ := l.Projection.storageSafeMessage(ctx, msg)
			text = hostmarker.StripParrotedTransportMarkers(screened.Content)
		}
	}
	if strings.TrimSpace(text) == "" {
		return midTurnCarrierAudit{audit: guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnSilent}}
	}
	ev, err := guidance.MidTurnEvidence(ctx, l.Closeout.Deps.EvidenceLedger, sessionID, history)
	if err != nil {
		slog.WarnContext(ctx, "mid-turn note evidence unavailable; text stays unpublished", "session_id", sessionID, "error", err)
		return midTurnCarrierAudit{audit: guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnWithhold, Code: policycode.MidTurnNoteEvidenceUnreadable.String()}}
	}
	presentable := guidance.SessionPresentableArtifactIDs(history)
	audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
		Text:              text,
		Roots:             l.Context.citationRoots(ctx, sess),
		SurfaceID:         surfaceID,
		Evidence:          ev,
		Presentable:       presentable,
		CitationsRequired: guidance.IntentWindowHasObservations(history, ev) && guidance.CloseoutLedgerHasCitableEvidence(ev),
		RecentHandles:     guidance.IntentWindowHandles(history, midTurnHandleSample),
	})
	return midTurnCarrierAudit{
		audit:        audit,
		screenedText: text,
		evidence:     ev,
		presentable:  presentable,
	}
}

func (l *toolBatch) recordPendingMidTurnNoteRepair(
	ctx context.Context,
	sessionID string,
	history []api.Message,
	carrierID, surfaceID string,
	res midTurnCarrierAudit,
	audit *guidance.MidTurnNoteAudit,
	st *promptLoopTurnState,
) {
	if l == nil || l.Closeout == nil || l.Closeout.Deps.MidTurnNoteRepairs == nil || audit == nil {
		return
	}
	boundaryJSON, err := guidance.CaptureMidTurnEvidenceBoundary(res.evidence, res.presentable)
	if err != nil {
		slog.WarnContext(ctx, "capture mid-turn note evidence boundary", "session_id", sessionID, "carrier_id", carrierID, "error", err)
		return
	}
	created, err := l.Closeout.Deps.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sessionID,
		CarrierID:            carrierID,
		IntentID:             currentUserIntentID(history),
		SurfaceID:            surfaceID,
		ScreenedDraftRef:     carrierID,
		ScreenedDraftText:    res.screenedText,
		EvidenceBoundaryJSON: boundaryJSON,
	})
	if err != nil {
		slog.WarnContext(ctx, "persist pending mid-turn note repair", "session_id", sessionID, "carrier_id", carrierID, "error", err)
		return
	}
	if st != nil {
		st.midTurnRepairPending = true
	}
	if audit.Data == nil {
		audit.Data = map[string]any{}
	}
	audit.Data["mid_turn_repair_token"] = created.Token
}

func (l *toolBatch) retirePendingMidTurnNoteRepair(ctx context.Context, sessionID string, st *promptLoopTurnState) error {
	if l == nil || l.Closeout == nil || l.Closeout.Deps.MidTurnNoteRepairs == nil {
		return nil
	}
	if st != nil && !st.midTurnRepairPending {
		return nil
	}
	if err := l.Closeout.Deps.MidTurnNoteRepairs.RetirePendingMidTurnNoteRepair(ctx, sessionID); err != nil {
		return err
	}
	if st != nil {
		st.midTurnRepairPending = false
	}
	return nil
}

// commitMidTurnNote persists through the storage-safe path. A duplicate means an
// earlier attempt already committed this note.
func (l *toolBatch) commitMidTurnNote(ctx context.Context, sessionID string, history []api.Message, note api.Message, lastToolTS *time.Time, st *promptLoopTurnState) ([]api.Message, error) {
	stampCommitOrderTS(&note, lastToolTS)
	stored, transient := l.Projection.storageSafeMessage(ctx, note)
	if err := l.Projection.persistStorageSafeMessages(ctx, sessionID, []api.Message{stored}, nil); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return history, err
	}
	return foldStorageSafeMessages(history, []api.Message{stored}, []*api.Message{transient}, st), nil
}

// settleExhaustedVisibility ends visibility repair for a wait, once per debt. The
// host reports worker state at most once per intent, so a model that never cites
// cannot turn repair into a stream of host speech; otherwise the wait goes ahead
// silently. Either way the draft stays unpublished and the model is told.
func (l *toolBatch) settleExhaustedVisibility(ctx context.Context, sess *api.Session, sessionID string, history []api.Message, carrierID, surfaceID string, lastToolTS *time.Time, st *promptLoopTurnState) ([]api.Message, error) {
	body := ""
	if !hostProgressPublished(history) {
		body = l.midTurnHostProgress(ctx, history, st)
	}
	if body != "" {
		note := api.Message{
			ID: hostProgressNoteID(carrierID), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, NoteCarrierID: carrierID,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityTranscript, Content: body,
			// Structured worker facts in the host's words: nothing to trace or cite.
			Grounding: &api.CitationGrounding{Traced: true, EvidenceOptional: true},
		}
		var err error
		if history, err = l.commitMidTurnNote(ctx, sessionID, history, note, lastToolTS, st); err != nil {
			return history, err
		}
	}
	slog.InfoContext(ctx, "mid-turn visibility repair exhausted", "session_id", sessionID, "surface", surfaceID)
	l.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, guidance.MidTurnNoteAudit{Code: policycode.MidTurnNoteWaitFallback.String()})
	return history, nil
}

// hostProgressNoteID differs from the carrier's derived note, so the model reads
// this row: it holds the host's words, which no carrier repeats.
func hostProgressNoteID(carrierID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("agent-note-host:"+carrierID)).String()
}

// hostProgressPublished finds this intent's host note by its derived ID.
func hostProgressPublished(history []api.Message) bool {
	window := history[api.UserIntentBoundary(history):]
	derived := make(map[string]struct{})
	for _, msg := range window {
		if msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			derived[hostProgressNoteID(msg.ID)] = struct{}{}
		}
	}
	return slices.ContainsFunc(window, func(msg api.Message) bool {
		_, ok := derived[msg.ID]
		return ok
	})
}

// midTurnHostProgress renders only structured dispatch and result facts.
func (l *toolBatch) midTurnHostProgress(ctx context.Context, history []api.Message, st *promptLoopTurnState) string {
	workers := guidance.IntentWindowWorkerFacts(history)
	if len(workers) == 0 || l.Closeout.Deps.RenderHostKick == nil {
		return ""
	}
	reader := turnReader(st)
	if !reader.Valid() {
		slog.WarnContext(ctx, "mid-turn host progress has no request reader")
		return ""
	}
	body, err := l.Closeout.Deps.RenderHostKick(ctx, reader, midTurnHostProgressKick, map[string]any{"workers": workers})
	if err != nil {
		slog.WarnContext(ctx, "render mid-turn host progress", "error", err)
		return ""
	}
	return strings.TrimSpace(body)
}

// notifyMidTurnWithheld queues one structured notice for the next model request.
// The notice is advisory, so a delivery failure never stops the tools.
func (l *toolBatch) notifyMidTurnWithheld(ctx context.Context, sess *api.Session, sessionID, surfaceID string, audit guidance.MidTurnNoteAudit) {
	if l.Closeout.Deps.EvaluateMidTurnNote == nil {
		return
	}
	gc := oar.NewGuardContext()
	gc.Session.SessionID = sessionID
	gc.Session.Surface = strings.TrimSpace(surfaceID)
	gc.Session.MidTurnCitationsRequired = audit.CitationsRequired
	gc.Session.MidTurnCitationAttempted = audit.Attempted
	gc.Rejection.RejectObservation = guidance.MidTurnObservation(audit.Code)
	gc.PutRejectData(audit.Code, audit.Data)
	if err := l.Closeout.Deps.EvaluateMidTurnNote(ctx, sess, gc); err != nil {
		slog.WarnContext(ctx, "mid-turn note feedback", "session_id", sessionID, "code", audit.Code, "error", err)
	}
}
