package phases

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sessionposture "github.com/lycaon/lycaon/internal/session/posture"

	"github.com/lycaon/lycaon/internal/conditions"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// transitionPayload identifies a choice in the command journal.
type transitionPayload struct {
	TransitionID string `json:"transition_id"`
	Actor        string `json:"actor"`
}

// FireTransition applies an authenticated choice edge.
func (m *Service) FireTransition(ctx context.Context, runID, transitionID, actor string) (*api.WorkflowRun, error) {
	actor = strings.TrimSpace(actor)
	transitionID = strings.TrimSpace(transitionID)
	switch actor {
	case workflowdef.TransitionActorHuman, workflowdef.TransitionActorCoordinator:
	default:
		return nil, fmt.Errorf("%w: %q", runstate.ErrTransitionActorDenied, actor)
	}
	if transitionID == "" {
		return nil, runstate.ErrTransitionUnknown
	}
	payload := transitionPayload{TransitionID: transitionID, Actor: actor}
	if replayed, ok, err := m.Journal.ReplayAndReconcile(ctx, runID, runstate.FireTransitionCommandKind, payload, nil); err != nil || ok {
		return replayed, err
	}

	unlockVars := m.Vars.LockOnce(runID)
	defer unlockVars()
	exit, err := m.decideTransition(ctx, runID, transitionID, actor)
	if err != nil {
		return nil, err
	}
	exit.release = unlockVars
	return exit.take(ctx)
}

// decideTransition decides a declared choice out of the run's phase for actor.
// The caller has locked the run's variables.
func (m *Service) decideTransition(ctx context.Context, runID, transitionID, actor string) (*Exit, error) {
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	evaluation := m.EvaluateTransition(ctx, run, TransitionRequest{
		ExpectedRevision: runstate.ExpectedRevision(ctx), EdgeID: transitionID, Actor: actor, AskRound: inAskRound(ctx),
	})
	if check, refused := evaluation.Refusal(); refused {
		if errors.Is(check.refusal, runstate.ErrTransitionUnknown) || errors.Is(check.refusal, runstate.ErrTransitionNotArmed) {
			return nil, fmt.Errorf("%w: %q", check.refusal, transitionID)
		}
		return nil, check.refusal
	}
	manifest, vars, next := evaluation.manifest, evaluation.vars, evaluation.way.target
	target, _ := manifest.PhaseForRun(run, next)

	prevPhase := run.CurrentPhase
	projectDir := m.Resolver.ProjectDirForRun(ctx, run)

	// Target proofs start empty.
	vars = clearChoiceEntryProofs(vars, target)
	vars, workerMutation := prepareTopologyPhaseEntry(vars, target)
	run.CurrentPhase = next
	vars, err = ApplyPhaseOnEnter(ctx, PhaseEnterRequest{
		SessionID: run.SessionID, Manifest: manifest, PhaseID: next,
		Vars: vars, BlueprintPath: run.BlueprintPath, ChoiceEntry: true,
		ReviewSpawnFilter: m.ReviewSpawnFilter,
	})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	run.UpdatedAt = now
	terminalSink := runstate.CompleteTerminalPhaseEntry(run, target, now)
	var posture api.SessionPosture
	if sessionposture.ValidSessionPosture(target.OnEnter.SetPosture) {
		posture = api.SessionPosture(target.OnEnter.SetPosture)
	}
	messages := make([]api.Message, 0, 2)
	if phaseID, feedback, pending := runstate.PendingPromptFromVars(vars); pending {
		var feedbackMessage *api.Message
		vars, feedbackMessage = runstate.BuildFeedbackAnnouncement(run, phaseID, feedback, vars,
			runstate.CommandMessageID(run, runstate.FireTransitionCommandKind, "feedback:"+phaseID))
		if feedbackMessage != nil {
			messages = append(messages, *feedbackMessage)
		}
	}
	if terminalSink {
		boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
		run.EndMessageID = boundary.ID
		messages = append(messages, boundary)
	} else {
		wakeOwed := !NeedsPhaseEnterChildInvoke(target, vars)
		vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
			EntryID:       run.Revision + 1,
			Kind:          runstate.PhaseWakeEntry,
			Phase:         next,
			PreviousPhase: prevPhase,
			WakeOwed:      wakeOwed,
		})
	}
	command := runstate.CommandMeta{Kind: runstate.FireTransitionCommandKind, Payload: transitionPayload{TransitionID: transitionID, Actor: actor}}
	exit, err := m.newExit(ctx, run, prevPhase, command, vars, messages, posture, workerMutation, 0, func(ctx context.Context) (*api.WorkflowRun, int64, error) {
		m.Feedback.NotifyPending(ctx, run.SessionID, vars)
		if runstate.RunHasBlueprint(run) {
			_ = m.Plans.SyncTranscriptForRun(ctx, run, false)
		}
		return m.finishPhaseEntry(ctx, run, manifest, projectDir, prevPhase, next, vars, terminalSink, false, true, AdvanceOptions{})
	})
	if err != nil {
		return nil, err
	}
	exit.convergeAfter(m, manifest)
	return exit, nil
}

// prepareTopologyPhaseEntry clears prior completion marks for a topology-bound
// phase and requests superseding any open workers of that phase in the same
// transition transaction.
func prepareTopologyPhaseEntry(vars map[string]any, target workflowdef.PhaseDef) (map[string]any, runstate.WorkerMutation) {
	if !target.TopologyBound() {
		return vars, runstate.WorkerMutation{}
	}
	return runstate.ClearTopologyStages(vars, target.BoundStages()), runstate.WorkerMutation{SupersedePhase: target.ID}
}

// clearChoiceEntryProofs resets evidence scoped to the target phase.
func clearChoiceEntryProofs(vars map[string]any, target workflowdef.PhaseDef) map[string]any {
	vars = runstate.CloneVars(vars)
	for _, gate := range target.Gates {
		gate = strings.TrimSpace(gate)
		if gate == "" {
			continue
		}
		vars = runstate.SetGateSatisfied(vars, gate, false)
	}
	conditions.DeleteDotPath(vars, "phase_skipped."+target.ID)
	vars = runstate.SeenHostAdvance(vars)
	vars = runstate.SetHostVar(vars, runstate.ReviewLoopAttemptPath(target.ID), "0")
	return vars
}

func declaresHumanApproval(manifest workflowdef.Manifest, phaseID string) bool {
	def, ok := manifest.PhaseByID(phaseID)
	return ok && def.HumanApproval != nil
}
