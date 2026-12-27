package phases

import (
	"context"
	"errors"
	"fmt"
	sessionposture "github.com/lycaon/lycaon/internal/session/posture"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	payload := struct {
		TransitionID string `json:"transition_id"`
		Actor        string `json:"actor"`
	}{TransitionID: transitionID, Actor: actor}
	if replayed, ok, err := m.Journal.Replay(ctx, runID, "fire_transition", payload); err != nil || ok {
		return replayed, err
	}

	unlockVars := m.Vars.Lock(runID)
	varsUnlocked := false
	defer func() {
		if !varsUnlocked {
			unlockVars()
		}
	}()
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
	target, _ := manifest.PhaseByID(next)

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
			runstate.CommandMessageID(run, "fire_transition", "feedback:"+phaseID))
		if feedbackMessage != nil {
			messages = append(messages, *feedbackMessage)
		}
	}
	if terminalSink {
		boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
		run.EndMessageID = boundary.ID
		messages = append(messages, boundary)
	}
	if err := m.Journal.CommitMessages(ctx, run, "fire_transition", payload, vars, messages, posture, workerMutation, nil); err != nil {
		return nil, err
	}
	m.Feedback.NotifyPending(ctx, run.SessionID, vars)
	unlockVars()
	varsUnlocked = true
	if runstate.RunHasBlueprint(run) {
		_ = m.Plans.SyncTranscriptForRun(ctx, run, false)
	}
	var enterErr error
	if def, ok := manifest.PhaseByID(next); ok && !terminalSink {
		m.Entries.Trigger(ctx, run, projectDir, def)
		rc := &RunContext{
			SessionID:       run.SessionID,
			RunID:           run.ID,
			WorkflowID:      run.WorkflowID,
			WorkflowVersion: run.WorkflowVersion,
			Phase:           next,
			PreviousPhase:   prevPhase,
		}
		if m.PhaseEnterHook != nil {
			enterErr = m.PhaseEnterHook(ctx, rc, def)
		}
	}
	m.Publication.PublishPhaseAdvanced(ctx, run, prevPhase)
	if enterErr != nil {
		return nil, enterErr
	}
	if !runstate.InReconcileStep(ctx) && m.Settlement != nil {
		enteredDef, hasEnteredDef := manifest.PhaseByID(next)
		if terminalSink || (hasEnteredDef && NeedsPhaseEnterChildInvoke(enteredDef, vars)) {
			reconciled, err := m.Settlement.ReconcileRun(ctx, run.ID)
			if err != nil {
				return nil, err
			}
			if reconciled != nil {
				run = reconciled
			}
		}
	}
	return m.convergeEnteredPhases(ctx, run, manifest)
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
	vars = runstate.SetHostVar(vars, runstate.ReviewLoopAttemptPath(target.ID), "0")
	return vars
}

func declaresHumanApproval(manifest workflowdef.Manifest, phaseID string) bool {
	def, ok := manifest.PhaseByID(phaseID)
	return ok && def.HumanApproval != nil
}
