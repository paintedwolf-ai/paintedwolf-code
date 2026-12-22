package assembly

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// appendPreHistorySystemInjects adds the session's standing blocks before history.
func (e *turnContextAssembler) appendPreHistorySystemInjects(
	ctx context.Context,
	sess *api.Session,
	turn *TurnAssemblyScratch,
	out []api.Message,
	lastStableIdx int,
) ([]api.Message, int) {
	if injectMsgs := e.agentsMDIndexInject(ctx, sess, turn); len(injectMsgs) > 0 {
		out = append(out, injectMsgs...)
		lastStableIdx = len(out) - 1
	}
	return out, lastStableIdx
}

// interleaveSourceBriefs places each turn's source-change brief directly
// before the prompt that opened the turn, where its window ends. Briefs are
// fixed at turn open, so history stays append-only until the surface's tools
// change, when the provider's cached prefix has already moved.
func (e *turnContextAssembler) interleaveSourceBriefs(ctx context.Context, sess *api.Session, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, messages []api.Message) []api.Message {
	if e == nil || e.surface == nil {
		return messages
	}
	reader, err := e.surface.turnReader(ctx, sess, frame, history, turn)
	if err != nil {
		return messages
	}
	sourceHistoryAddressable := e.surface.toolAddressable(ctx, sess, frame, history, turn, "source_history")
	blocks := e.sourceBriefBlocks(ctx, sess, reader, sourceHistoryAddressable, turn)
	if len(blocks) == 0 {
		return messages
	}
	out := make([]api.Message, 0, len(messages)+len(blocks))
	for _, m := range messages {
		if block, ok := blocks[m.ID]; ok {
			out = append(out, api.Message{
				ID:   hostmarker.SourceChangesBlockPrefix + m.ID,
				Role: api.MessageRoleSystem, Content: block,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			})
		}
		out = append(out, m)
	}
	return out
}

// interleaveViewContexts places a prompt's recorded view directly before it
// when it differs from the view recorded before it in messages. Each block
// depends only on earlier messages, so history stays append-only.
func (e *turnContextAssembler) interleaveViewContexts(ctx context.Context, sess *api.Session, _ inject.CoordinatorTurnFrame, _ []api.Message, _ *TurnAssemblyScratch, messages []api.Message) []api.Message {
	out := make([]api.Message, 0, len(messages))
	var latest *api.ViewContext
	for _, m := range messages {
		if m.SourceContext != nil && m.SourceContext.View != nil && m.Role == api.MessageRoleUser && !reflect.DeepEqual(latest, m.SourceContext.View) {
			latest = m.SourceContext.View
			if block := inject.RenderViewContextBlock(ctx, e.deps.Injects, sess.ID, *latest); block != "" {
				out = append(out, api.Message{
					ID:   hostmarker.ViewContextBlockPrefix + m.ID,
					Role: api.MessageRoleSystem, Content: block,
					Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
				})
			}
		}
		out = append(out, m)
	}
	return out
}

func sourceBriefReaderKey(reader prompts.Reader, sourceHistoryAddressable bool) string {
	offered := sourceHistoryAddressable && slices.Contains(reader.Offered(), "source_history")
	requestable := sourceHistoryAddressable && slices.Contains(reader.Requestable(), "source_history") && slices.Contains(reader.Offered(), "request_tools")
	held := reader.Held()
	mutCapable := held[toolcontract.ReachCommandMutation] || held["code_rewrite"] || held["restore_version"] || held["plan_from_blueprint"]
	return fmt.Sprintf("%t:%t:%t", offered, requestable, mutCapable)
}

// sourceBriefBlocks renders the session's turn briefs once per prompt run, and
// again if the surface's source_history or mutation capability changes within it.
func (e *turnContextAssembler) sourceBriefBlocks(ctx context.Context, sess *api.Session, reader prompts.Reader, sourceHistoryAddressable bool, turn *TurnAssemblyScratch) map[string]string {
	key := sourceBriefReaderKey(reader, sourceHistoryAddressable)
	if turn != nil && turn.SourceBriefsLoaded && turn.SourceBriefsKey == key {
		return turn.SourceBriefBlocks
	}
	deps := e.deps
	var blocks map[string]string
	if deps.TurnSourceBriefs != nil {
		for openingID, brief := range deps.TurnSourceBriefs(ctx, sess) {
			if block := inject.RenderSourceChangesBlock(ctx, deps.Injects, reader, sess.ID, brief); block != "" {
				if blocks == nil {
					blocks = map[string]string{}
				}
				blocks[openingID] = block
			}
		}
	}
	if turn != nil {
		turn.SourceBriefBlocks, turn.SourceBriefsLoaded, turn.SourceBriefsKey = blocks, true, key
	}
	return blocks
}

// buildTailSystemInjects returns dynamic blocks and the final coordinator board.
func (e *turnContextAssembler) buildTailSystemInjects(
	ctx context.Context,
	sess *api.Session,
	coordinator bool,
	frame inject.CoordinatorTurnFrame,
	pendingKickIDs []string,
	history []api.Message,
	turn *TurnAssemblyScratch,
	policies []api.Message,
) ([]api.Message, error) {
	var tail []api.Message

	tail = append(tail, policies...)

	if coordinator {
		if block, ok := e.prependTransitionInject(ctx, sess, frame, history, turn); ok {
			tail = append(tail, api.Message{Role: api.MessageRoleSystem, Content: block})
		}
	}

	deps := e.deps
	if deps.CommandJobs != nil {
		jobs := deps.CommandJobs(sess.ID)
		var held []heldcall.Running
		if deps.HeldCalls != nil {
			held = deps.HeldCalls(sess.ID)
		}
		if len(jobs)+len(held) > 0 && e.surface != nil {
			surface := "worker"
			if coordinator {
				surface = "coordinator"
			}
			if reader, waitSchema, rErr := e.surface.commandJobsReader(ctx, sess, coordinator, frame, history, turn); rErr == nil {
				if block := inject.RenderCommandJobsBlock(ctx, deps.Injects, reader, waitSchema, sess.ID, jobs, held, time.Now().UTC(), surface); block != "" {
					tail = append(tail, api.Message{
						Role: api.MessageRoleSystem, Content: block,
						Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
					})
				}
			}
		}
	}

	if msg, ok, err := e.workerRoundInject(ctx, sess); err != nil {
		return tail, err
	} else if ok {
		tail = append(tail, msg)
	}
	if msg, ok, err := e.workerMessagesInject(ctx, sess, turn); err != nil {
		return tail, err
	} else if ok {
		tail = append(tail, msg)
	}
	if msg, ok := e.watchDeliveryInject(turn); ok {
		tail = append(tail, msg)
	}
	if coordinator && !sess.IsWorkerChild() && deps.Deliveries.CoordinationDenied != nil && deps.Injects != nil {
		notice, occID, ok, err := deps.Deliveries.CoordinationDenied.PrepareCoordinationDenied(ctx, sess)
		if err != nil {
			// Do not fail the coordinator turn on a transient notice error; leaving
			// PendingCoordinationDenied unset preserves the durable occurrence for retry.
			slog.WarnContext(ctx, "prepare coordination denied notice", "session_id", sess.ID, "error", err)
		} else if ok {
			if block := inject.RenderCoordinationDeniedBlock(ctx, deps.Injects, sess.ID, notice); block != "" {
				reqID := uuid.NewString()
				if bindErr := deps.Deliveries.CoordinationDenied.BindCoordinationDeniedRequest(ctx, sess.ID, occID, reqID); bindErr != nil {
					slog.WarnContext(ctx, "bind coordination denied request", "session_id", sess.ID, "occurrence_id", occID, "error", bindErr)
				} else {
					if turn != nil {
						turn.PendingCoordinationDenied = CoordinationDeniedDelivery{OccurrenceID: occID, RequestID: reqID}
					}
					tail = append(tail, api.Message{
						ID:   inject.CoordinationDeniedMessageID(occID, reqID),
						Role: api.MessageRoleSystem, Content: block,
						Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
					})
				}
			}
		}
	}

	if coordinator && !sess.IsWorkerChild() {
		surfaceID := ""
		if turn != nil {
			surfaceID = turn.SurfaceID
		}
		if injectMsgs := e.prependSynthesisEvidenceInject(ctx, sess, surfaceID); len(injectMsgs) > 0 {
			tail = append(tail, injectMsgs...)
		}
		if block, ok := e.turnStateInject(ctx, sess, frame, history, turn); ok {
			tail = append(tail, api.Message{
				Role: api.MessageRoleSystem, Content: block,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			})
		}
	}

	if coordinator && deps.CoordinatorFrame != nil && deps.Injects != nil {
		injectMsgs, err := e.prependCoordinatorRunInject(ctx, sess, frame, pendingKickIDs, turn, history)
		if err != nil {
			return tail, err
		}
		tail = append(tail, injectMsgs...)
	}

	if sess.IsWorkerChild() && deps.Board != nil {
		if block, ok := e.workerBoard(ctx, sess, frame, turn); ok {
			tail = append(tail, api.Message{Role: api.MessageRoleSystem, Content: block})
		}
	}

	return tail, nil
}

// boardOrientRefreshLimit bounds frame refreshes after orientation advances a run.
const boardOrientRefreshLimit = 3

// prepareCoordinatorBoard refreshes state after board-driven advancement.
func (e *turnContextAssembler) prepareCoordinatorBoard(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (inject.CoordinatorTurnFrame, string, error) {
	deps := e.deps
	if deps.Board == nil {
		return frame, "", nil
	}
	if scoped, ok := deps.Board.(interface {
		WithRepositoryFacts(context.Context) context.Context
	}); ok {
		ctx = scoped.WithRepositoryFacts(ctx)
	}
	resolveBoardReader := func(f *inject.CoordinatorTurnFrame) prompts.Reader {
		if e.surface == nil {
			return prompts.Reader{}
		}
		f.Roster = e.surface.resolveTurnRoster(ctx, sess, *f, history, turn)
		r, _ := e.surface.turnReader(ctx, sess, *f, history, turn)
		return r
	}
	run := frame.RunContext
	block, changed := deps.Board.PrependBoardIfChanged(ctx, sess, resolveBoardReader(&frame), run)
	// The board marks each run and phase oriented once, so every inject it
	// renders is recorded; a refresh onto another run or phase renders a new one.
	for pass := 0; changed && deps.BoardOrientReady != nil; pass++ {
		if hash := deps.Board.BoardInjectHash(sess.ID); hash != "" {
			if err := deps.BoardOrientReady.RecordBoardOrientReady(ctx, sess.ID, hash); err != nil {
				deps.Board.InvalidateOrientation(sess.ID)
				return frame, "", err
			}
			if e.surface != nil {
				e.surface.invalidateState()
			}
			frame.SessionState = nil
		}
		if deps.CoordinatorFrame == nil || pass == boardOrientRefreshLimit {
			break
		}
		refreshed, err := deps.CoordinatorFrame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess)
		if err != nil {
			deps.Board.InvalidateOrientation(sess.ID)
			return frame, "", err
		}
		machine := frame.Machine
		postureRules := frame.PostureRules
		projectRootCount := frame.ProjectRootCount
		overlayRootPaths := frame.OverlayRootPaths
		frame = refreshed
		inject.StampMachine(&frame, machine)
		frame.PostureRules = postureRules
		frame.ProjectRootCount = projectRootCount
		frame.OverlayRootPaths = overlayRootPaths
		if e.surface != nil {
			e.surface.stampCurrentState(&frame)
		}
		if frame.RunContext.RunID == run.RunID && frame.RunContext.CurrentPhase == run.CurrentPhase {
			break
		}
		run = frame.RunContext
		var refreshedBlock string
		refreshedBlock, changed = deps.Board.PrependBoardIfChanged(ctx, sess, resolveBoardReader(&frame), run)
		if changed {
			block = refreshedBlock
		}
	}
	if strings.TrimSpace(block) == "" && turn.Iteration > 0 {
		block = turn.BoardBlock
		// A turn that moved surface renders the board for the surface it is on.
		if turn.BoardSurfaceID != turn.SurfaceID {
			deps.Board.InvalidateOrientation(sess.ID)
			if refreshed, changed := deps.Board.PrependBoardIfChanged(ctx, sess, resolveBoardReader(&frame), frame.RunContext); changed {
				block = refreshed
				if hash := deps.Board.BoardInjectHash(sess.ID); hash != "" && deps.BoardOrientReady != nil {
					if err := deps.BoardOrientReady.RecordBoardOrientReady(ctx, sess.ID, hash); err != nil {
						deps.Board.InvalidateOrientation(sess.ID)
						return frame, "", err
					}
					if e.surface != nil {
						e.surface.invalidateState()
					}
					frame.SessionState = nil
				}
			}
		}
	}
	if strings.TrimSpace(block) != "" {
		hash := deps.Board.BoardInjectHash(sess.ID)
		turn.BoardBlock = block
		turn.BoardKey = boardInjectFingerprint(hash, strings.TrimSpace(frame.RunContext.CurrentPhase))
		turn.BoardSurfaceID = turn.SurfaceID
	}
	return frame, block, nil
}

func (e *turnContextAssembler) turnStateInject(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (string, bool) {
	if e == nil || e.deps.Injects == nil || sess == nil || e.surface == nil {
		return "", false
	}
	implState := e.surface.sessionState(ctx, sess)
	reader, err := e.surface.turnReader(ctx, sess, frame, history, turn)
	if err != nil {
		return "", false
	}

	in := inject.TurnStateInjectInput{
		Reader:           reader,
		ProgressSnapshot: progressSnapshotForTurn(implState.ProgressSnapshot, history),
		ProgressMissing:  implState.ProgressMissing,
		VerifyRequired:   frame.RequiresEvidence("verify"),
	}
	if e.deps.Workers.Roster != nil {
		workers, omitted, err := e.deps.Workers.Roster(ctx, sess.ID)
		if err != nil {
			slog.WarnContext(ctx, "worker roster for turn state", "session_id", sess.ID, "error", err)
		}
		in.Workers, in.WorkersOmitted = workers, omitted
	}

	block, err := inject.RenderTurnStateBlock(ctx, e.deps.Injects, sess.ID, in)
	if err != nil || strings.TrimSpace(block) == "" {
		return "", false
	}
	return block, true
}
