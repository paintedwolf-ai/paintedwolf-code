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
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	midTurnHostProgressKick = "coordinator-mid-turn-host-progress"
	midTurnHandleSample     = 6
)

// publishMidTurnText decides the fate of a carrier's text before its first tool
// runs. It never stops the tools: only a storage failure on a note it means to
// publish ends the batch, because claiming publication would be false. starting holds
// the calls about to run: none in a batch that cannot start, where no wait goes ahead.
// The returned function is due after the calls: whether a wait among them was
// refused decides if the model still has to be told that the text cites nothing.
func (l *toolBatch) publishMidTurnText(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	carrierID, surfaceID string,
	starting []api.ToolCall,
	lastToolTS *time.Time,
	st *promptLoopTurnState,
) ([]api.Message, func(after []api.Message), error) {
	carrierID = strings.TrimSpace(carrierID)
	if sess == nil || sess.IsWorkerChild() || carrierID == "" || !surface.PublishesMidTurnText(surfaceID) {
		return history, nil, nil
	}
	audit := l.auditCarrier(ctx, sess, sessionID, history, carrierID, surfaceID, st != nil && st.carrierRepairs)
	if audit.Outcome == guidance.MidTurnPublish {
		note := api.Message{
			ID: api.MidTurnNoteID(carrierID), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, NoteCarrierID: carrierID,
			Visibility: api.MessageVisibilityTranscript, Content: audit.Content,
			Grounding: audit.Grounding, ArtifactIDs: audit.ArtifactIDs,
			SourceContext: l.Closeout.midTurnNoteSourceContext(ctx, sessionID, audit.Content, st),
		}
		var err error
		if history, err = l.commitMidTurnNote(ctx, sessionID, history, note, lastToolTS, st); err != nil {
			return history, nil, err
		}
	}
	if audit.Outcome == guidance.MidTurnWithhold && guidance.MidTurnNoteChargesFriction(audit.Code) && l.Closeout.Deps.RecordGroundingFriction != nil {
		_, _ = l.Closeout.Deps.RecordGroundingFriction(ctx, sessionID)
	}
	hasWait := slices.ContainsFunc(starting, func(call api.ToolCall) bool { return guard.MayParkOnHostCondition(ctx, call.Name, call.Args) })
	visibility := guard.DeriveWaitVisibility(ctx, history)
	if hasWait && visibility.NeedsFallback() {
		settled, err := l.settleExhaustedVisibility(ctx, sess, sessionID, history, carrierID, surfaceID, lastToolTS, st, audit)
		return settled, nil, err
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
		audit.UncitedTold = guidance.UncitedTextTold(history)
		if hasWait && audit.Code == policycode.MidTurnNoteUngrounded.String() && !visibility.CitationAttempted {
			return history, func(after []api.Message) {
				if !waitRefusedOver(after, starting) {
					l.notifyMidTurnWithheld(context.WithoutCancel(ctx), sess, sessionID, surfaceID, audit)
				}
			}, nil
		}
		l.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, audit)
	}
	return history, nil, nil
}

// waitRefusedOver reports that the result of one of calls refused a wait over the
// text beside it, and so told the model about that text.
func waitRefusedOver(history []api.Message, calls []api.ToolCall) bool {
	return slices.ContainsFunc(history, func(msg api.Message) bool {
		return guard.RefusedForVisibility(msg) && slices.ContainsFunc(calls, func(call api.ToolCall) bool { return call.ID == msg.ToolResult.ToolCallID })
	})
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

// auditCarrier judges the carrier's screened text against the evidence observed
// before its tools run.
func (l *toolBatch) auditCarrier(ctx context.Context, sess *api.Session, sessionID string, history []api.Message, carrierID, surfaceID string, repairs bool) guidance.MidTurnNoteAudit {
	noteID := api.MidTurnNoteID(carrierID)
	text := ""
	for _, msg := range history {
		if msg.ID == noteID {
			return guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnSilent}
		}
		if msg.ID == carrierID {
			// History may hold the raw overlay of a redacted carrier.
			screened, _ := l.Projection.storageSafeMessage(ctx, msg)
			text = hostmarker.StripParrotedTransportMarkers(screened.Content)
		}
	}
	if repairs {
		// The directives answer the repair request; only the words beside them are an update.
		text, _ = guidance.SplitRepairDirectives(text)
	}
	if strings.TrimSpace(text) == "" {
		return guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnSilent}
	}
	ev, err := guidance.MidTurnEvidence(ctx, l.Closeout.Deps.EvidenceLedger, sessionID, history)
	if err != nil {
		slog.WarnContext(ctx, "mid-turn note evidence unavailable; text stays unpublished", "session_id", sessionID, "error", err)
		return guidance.MidTurnNoteAudit{Outcome: guidance.MidTurnWithhold, Code: policycode.MidTurnNoteEvidenceUnreadable.String()}
	}
	return guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
		Text:              text,
		Roots:             l.Context.citationRoots(ctx, sess),
		SurfaceID:         surfaceID,
		Evidence:          ev,
		Presentable:       guidance.SessionPresentableArtifactIDs(history),
		CitationsRequired: guidance.IntentWindowHasObservations(history, ev) && guidance.CloseoutLedgerHasCitableEvidence(ev),
		RecentHandles:     guidance.IntentWindowHandles(history, midTurnHandleSample),
	})
}

// commitMidTurnNote persists through the storage-safe path. A duplicate means an
// earlier attempt already committed this note.
func (l *toolBatch) commitMidTurnNote(ctx context.Context, sessionID string, history []api.Message, note api.Message, lastToolTS *time.Time, st *promptLoopTurnState) ([]api.Message, error) {
	stampCommitOrderTS(&note, lastToolTS)
	stored, transient := l.Projection.storageSafeMessage(ctx, note)
	if err := l.Projection.persistStorageSafeMessages(ctx, sessionID, []api.Message{stored}); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return history, err
	}
	return foldStorageSafeMessages(history, []api.Message{stored}, []*api.Message{transient}, st), nil
}

// settleExhaustedVisibility ends visibility repair for a wait, once per debt. The
// host reports worker state at most once per intent, so a model that never cites
// cannot turn repair into a stream of host speech; otherwise the wait goes ahead
// silently. Either way the draft stays unpublished and the model is told once, with
// what was wrong with this response's text if it was withheld.
func (l *toolBatch) settleExhaustedVisibility(ctx context.Context, sess *api.Session, sessionID string, history []api.Message, carrierID, surfaceID string, lastToolTS *time.Time, st *promptLoopTurnState, audit guidance.MidTurnNoteAudit) ([]api.Message, error) {
	body := ""
	if !hostProgressPublished(history) {
		body = l.midTurnHostProgress(ctx, sess, st)
	}
	if body != "" {
		note := api.Message{
			ID: hostProgressNoteID(carrierID), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, NoteCarrierID: carrierID,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityTranscript, Content: body,
			// A count of workers in the host's words: nothing to trace or cite.
			Grounding: &api.CitationGrounding{Traced: true, EvidenceOptional: true},
		}
		var err error
		if history, err = l.commitMidTurnNote(ctx, sessionID, history, note, lastToolTS, st); err != nil {
			return history, err
		}
	}
	slog.InfoContext(ctx, "mid-turn visibility repair exhausted", "session_id", sessionID, "surface", surfaceID)
	var told guidance.MidTurnNoteAudit
	if audit.Outcome == guidance.MidTurnWithhold {
		told = audit
		told.EvidenceUnreadable = audit.Code == policycode.MidTurnNoteEvidenceUnreadable.String()
	}
	told.Code = policycode.MidTurnNoteWaitFallback.String()
	l.notifyMidTurnWithheld(ctx, sess, sessionID, surfaceID, told)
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

// midTurnHostProgress states how many of the chat's workers run.
func (l *toolBatch) midTurnHostProgress(ctx context.Context, sess *api.Session, st *promptLoopTurnState) string {
	running := l.Context.orchestrateSessionState(ctx, sess).WorkersInFlight
	if running == 0 || l.Closeout.Deps.RenderHostKick == nil {
		return ""
	}
	reader := turnReader(st)
	if !reader.Valid() {
		slog.WarnContext(ctx, "mid-turn host progress has no request reader")
		return ""
	}
	body, err := l.Closeout.Deps.RenderHostKick(ctx, reader, midTurnHostProgressKick, map[string]any{"workers_in_flight": running})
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
	gc.Session.MidTurnUncitedTold = audit.UncitedTold
	gc.Session.MidTurnRepairMoot = audit.RepairMoot
	gc.Session.MidTurnEvidenceUnreadable = audit.EvidenceUnreadable
	gc.Rejection.RejectObservation = guidance.MidTurnObservation(audit.Code)
	gc.PutRejectData(audit.Code, audit.Data)
	if err := l.Closeout.Deps.EvaluateMidTurnNote(ctx, sess, gc); err != nil {
		slog.WarnContext(ctx, "mid-turn note feedback", "session_id", sessionID, "code", audit.Code, "error", err)
	}
}
