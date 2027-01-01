package assembly

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *turnContextAssembler) appendWorkerLegInject(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) ([]api.Message, error) {
	deps := e.deps
	legCtx, err := deps.Workers.Leg.BuildWorkerPromptContext(ctx, sess.ID, sess)
	if err != nil {
		return nil, err
	}
	legCtx.Checklist = FilterChecklistDedup(legCtx.Checklist, turn.ProcessSteps)
	if deps.Deliveries.SiblingNotes != nil {
		page, err := deps.Deliveries.SiblingNotes.PrepareSiblingNotes(ctx, sess.ID, siblingNoteInjectCap)
		if err != nil {
			return nil, err
		}
		legCtx.SiblingNotes = page.Notes
		legCtx.SiblingNotesMore = page.More
		legCtx.SiblingNotesAfter = page.Cursor
		turn.LastSeenSiblingNoteID = page.Cursor
		turn.PendingSiblingNotes = page.Notes
	}
	if deps.PeerReservations != nil {
		holds, err := deps.PeerReservations.PeerReservations(ctx, sess.ID)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			slog.WarnContext(ctx, "worker briefing: path reservations unread", "session_id", sess.ID, "error", err)
		}
		legCtx.ReservedPaths, legCtx.ReservedPathsUnread = holds, err != nil
		legCtx.OtherWorkers, err = deps.PeerReservations.OtherWorkers(ctx, sess.ID)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			slog.WarnContext(ctx, "worker briefing: other workers unread", "session_id", sess.ID, "error", err)
		}
	}
	if deps.Injects == nil {
		return nil, fmt.Errorf("worker-leg inject: inject renderer not configured")
	}
	if e.surface == nil {
		return nil, fmt.Errorf("worker-leg inject: prompt surface not configured")
	}
	reader, err := e.surface.workerTurnReader(ctx, sess, inject.CoordinatorTurnFrame{}, turn)
	if err != nil {
		return nil, fmt.Errorf("worker-leg inject reader: %w", err)
	}
	var guidance []api.Message
	if strings.TrimSpace(legCtx.AgentsMDMessage.Content) != "" {
		guidance = append(guidance, legCtx.AgentsMDMessage)
	}
	block, err := inject.RenderWorkerLegInject(ctx, deps.Injects, reader, sess.ID, legCtx)
	if err != nil {
		return nil, fmt.Errorf("worker-leg inject: %w", err)
	}
	if strings.TrimSpace(block) == "" {
		return guidance, nil
	}
	hostCtx := legCtx
	hostCtx.ScanDigest = nil
	hostCtx.HasPeerFindings = len(legCtx.SiblingNotes) > 0
	hostCtx.SiblingNotes = nil
	hostBlock, err := inject.RenderWorkerLegInject(ctx, deps.Injects, reader, sess.ID, hostCtx)
	if err != nil {
		return nil, fmt.Errorf("worker-leg host projection: %w", err)
	}
	parts := workerLegContentParts(hostBlock, legCtx)
	return append(guidance, api.Message{
		Role:      api.MessageRoleSystem,
		Content:   block,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: parts,
	}), nil
}

func workerLegContentParts(hostBlock string, legCtx inject.WorkerLegContext) []api.MessageContentPart {
	parts := []api.MessageContentPart{{
		Content:   hostBlock,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
	}}
	if len(legCtx.ScanDigest) > 0 {
		parts = append(parts, api.MessageContentPart{
			Content: strings.Join(legCtx.ScanDigest, "\n"), Origin: api.MessageOriginRetrieval,
			Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: "scan_evidence",
		})
	}

	if peer := renderPeerNotesData(legCtx.SiblingNotes); peer != "" {
		parts = append(parts,
			api.MessageContentPart{
				Content: peer, Origin: api.MessageOriginPeerAgent,
				Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: "sibling_notes",
			},
		)
	}
	return parts
}

func renderPeerNotesData(notes []inject.SiblingNote) string {
	var lines []string
	for _, note := range notes {
		summary := strings.TrimSpace(note.Summary)
		if summary == "" {
			continue
		}
		line := summary
		if note.ID > 0 {
			line = fmt.Sprintf("finding %d: %s", note.ID, line)
		}
		if agent := strings.TrimSpace(note.Agent); agent != "" {
			line = agent + ": " + line
		}
		if ref := strings.TrimSpace(note.Ref); ref != "" {
			line += " (" + ref + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
