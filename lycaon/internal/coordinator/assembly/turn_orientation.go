package assembly

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

// turnContextAssembler projects volatile host state around stable prompt history.
type turnContextAssembler struct {
	surface promptProjection
	deps    turnContextDeps
}

func (e *turnContextAssembler) prependCoordinatorRunInject(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	pendingKickIDs []string,
	turn *TurnAssemblyScratch,
	history []api.Message,
) ([]api.Message, error) {
	deps := e.deps
	var out []api.Message
	runCtx := frame.RunContext
	if frame.Roster == nil {
		roster, err := e.surface.resolveTurnRoster(ctx, sess, frame, history, turn)
		if err != nil {
			return nil, err
		}
		frame.Roster = roster
	}

	// Workflow state is request-local and must accompany every bound request.
	if strings.TrimSpace(runCtx.WorkflowID) != "" {
		hintCodes := surface.StaticWorkflowHintCodes(runCtx, runCtx.HasComposeDraft)
		hintCodes = anchor.FilterSuppressedHintCodes(hintCodes, runCtx, pendingKickIDs...)
		snap := frame.Runtime
		// The binding selects the template stem.
		gateFeedback := deps.GateFeedback
		if archive := deps.WorkflowArchive; archive != nil {
			gateFeedback = gateFeedback.WithWorkflowArchive(archive(ctx, sess.ID))
		}
		wfReader, err := e.surface.turnReader(ctx, sess, frame, history, turn)
		if err != nil {
			return nil, fmt.Errorf("active-workflow reader: %w", err)
		}
		block, err := inject.RenderActiveWorkflowInject(ctx, deps.Injects, wfReader, sess.ID, frame, deps.WorkflowHints, hintCodes, gateFeedback)
		if err != nil {
			return nil, fmt.Errorf("active-workflow inject (%s): %w", inject.ActiveWorkflowRenderStem(ctx, sess.ID), err)
		}
		if strings.TrimSpace(block) != "" {
			out = append(out, api.Message{Role: api.MessageRoleSystem, Content: block})
		}
		if snap.Blueprint != nil {
			govBlock, err := inject.RenderBlueprintInject(ctx, deps.Injects, sess.ID, snap.Blueprint)
			if err != nil {
				return nil, fmt.Errorf("blueprint inject: %w", err)
			}
			if strings.TrimSpace(govBlock) != "" {
				out = append(out, api.Message{Role: api.MessageRoleSystem, Content: govBlock})
			}
		}
	}

	// Spawn-capable sessions always receive the active roster.
	if len(frame.Roster.Declared) > 0 {
		facts := frame.Roster.Facts
		spawnAgents := frame.Roster.Effective
		if len(spawnAgents) == 0 {
			return out, nil
		}
		reader, err := e.surface.turnReader(ctx, sess, frame, history, turn)
		if err != nil {
			return nil, fmt.Errorf("implement-spawn reader: %w", err)
		}
		block, err := inject.RenderImplementSpawnInject(
			ctx, deps.Injects, sess.ID, spawnAgents, spawn.MaxInFlightTaskWorkers, reader, facts.RepoKnownEmpty,
		)
		if err != nil {
			return nil, fmt.Errorf("implement-spawn inject: %w", err)
		}
		if strings.TrimSpace(block) != "" && e.surface.taskOffered(sess, facts.SurfaceID, facts.RootCount) {
			out = append(out, api.Message{Role: api.MessageRoleSystem, Content: block})
		}
	}
	return out, nil
}
func (e *turnContextAssembler) workerBoard(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	turn *TurnAssemblyScratch,
) (string, bool) {
	if e == nil || e.deps.Board == nil {
		return "", false
	}
	var reader prompts.Reader
	if e.surface != nil {
		reader, _ = e.surface.workerTurnReader(ctx, sess, frame, turn)
		reader = e.surface.withWorkspaceRoots(ctx, sess, reader, turn)
	}
	block, ok := e.deps.Board.WorkerBoard(ctx, sess, reader)
	if !ok {
		return "", false
	}
	turn.BoardBlock = block
	turn.BoardKey = e.deps.Board.BoardInjectHash(sess.ID)
	return block, true
}
func (e *turnContextAssembler) prependTransitionInject(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (string, bool) {
	if e == nil || !e.deps.PromptConfigured || sess == nil || turn == nil {
		return "", false
	}
	profile, implState := e.surface.coordinatorProfile(ctx, sess, frame, history, turn)
	previous := e.surface.loadExecutionModeState(sess.ID).LastFamily
	current := surfacecatalog.ExecutionMode(profile.SurfaceID)
	transition := surface.ComputeModeTransition(previous, current, turn.ModeTransitionCauses)
	if !inject.ShouldRenderTransitionInject(transition) {
		return "", false
	}
	key := inject.TransitionInjectKey(sess.ID, turn.PromptTurnSeq, transition)
	if turn.Iteration > 0 && key == turn.TransitionInjectKey && strings.TrimSpace(turn.TransitionInjectBlock) != "" {
		return turn.TransitionInjectBlock, true
	}
	if turn.Iteration > 0 && key == turn.TransitionInjectKey {
		return "", false
	}

	inj := e.deps.Injects
	if inj == nil {
		return "", false
	}
	reader, err := e.surface.turnReader(ctx, sess, frame, history, turn)
	if err != nil {
		return "", false
	}
	occ := map[string]any{"project_dir": sess.WorkspacePath}
	if roots, _, activePath, omitted, ok, err := e.surface.workspaceRootsForTurn(ctx, sess, turn); err == nil && ok {
		mergeWorkspaceRootTurnVars(occ, roots, activePath, omitted)
	}
	directWorkReturns := surface.DirectWorkReturns(surface.FlowTable{}, frame.RunContext, history, implState, sess)
	if err := prompts.MergeCoordinatorPromptVars(
		profile.SurfaceID,
		prompts.ExecutionModePromptTransition{
			ExecutionModePrevious: transition.ExecutionModePrevious,
			ExecutionModeEntered:  transition.ExecutionModeEntered,
			ExecutionModeLeft:     transition.ExecutionModeLeft,
			DirectWorkReturns:     directWorkReturns,
			SiblingsInFlight:      implState.WorkersInFlight,
		},
		implState.VerifyCommand,
		occ,
	); err != nil {
		return "", false
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectTransition, anchor.MatchContext{Surface: "coordinator", SessionID: sess.ID}, inj, reader, occ)
	if err != nil || strings.TrimSpace(block) == "" {
		return "", false
	}
	turn.TransitionInjectKey = key
	turn.TransitionInjectBlock = strings.TrimSpace(block)
	return turn.TransitionInjectBlock, true
}
