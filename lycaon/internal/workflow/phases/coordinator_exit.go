package phases

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// NextPhase names the exit to the phase's next step.
const NextPhase = "next"

// CoordinatorExit is a way out of a phase that a coordinator asks for.
type CoordinatorExit struct {
	// RunID and Phase are what the coordinator asked to leave. The exit is refused
	// once the run is anywhere else.
	RunID string
	Phase string
	// TransitionID is a declared choice of the phase. Empty and NextPhase are its
	// next step, unless the phase declares a choice with that name.
	TransitionID string
	// OperationID identifies the exit in the command journal.
	OperationID string
	AskRound    bool
}

// DecideCoordinatorExit decides q without committing it. The caller commits or
// drops the exit, and releases it either way. A refusal is a
// toolrejection.ToolReject.
func (m *Service) DecideCoordinatorExit(ctx context.Context, q CoordinatorExit) (*Exit, error) {
	unlockVars := m.Vars.LockOnce(q.RunID)
	exit, err := m.decideCoordinatorExit(ctx, q)
	if err != nil {
		unlockVars()
		err = coordinatorExitRefusal(err, q)
		if refused := toolrejection.AsToolReject(err); refused != nil {
			return nil, m.withOpenExits(ctx, refused, q)
		}
		return nil, err
	}
	exit.release = unlockVars
	return exit, nil
}

// withOpenExits adds to a refused exit the ways that the coordinator can take out
// of the run's phase as it stands now.
func (m *Service) withOpenExits(ctx context.Context, refused *toolrejection.ToolReject, q CoordinatorExit) error {
	run, err := m.Runs.Get(ctx, q.RunID)
	if err != nil {
		return err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return err
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return err
	}
	met := func(edge string) bool {
		return m.EvaluateTransition(ctx, run, TransitionRequest{EdgeID: edge, Actor: workflowdef.TransitionActorCoordinator, AskRound: q.AskRound}).Met()
	}
	open := []string{}
	for _, choice := range phase.Transitions {
		if met(choice.ID) {
			open = append(open, choice.ID)
		}
	}
	refused = refused.Clone()
	refused.Data["open_transitions"] = open
	refused.Data["next_phase_open"] = workflowdef.EffectiveAdvancePolicy(manifest, phase) == api.AdvanceWhenGateMetCoordinator && met("")
	return refused
}

func (m *Service) decideCoordinatorExit(ctx context.Context, q CoordinatorExit) (*Exit, error) {
	run, err := m.Runs.Get(ctx, q.RunID)
	if err != nil {
		return nil, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if q.TransitionID == NextPhase && !slices.ContainsFunc(phase.Transitions, func(t workflowdef.PhaseTransitionDef) bool { return t.ID == NextPhase }) {
		q.TransitionID = ""
	}
	ctx = withAskRound(runstate.WithCommandOperation(runstate.WithExpectedRevision(ctx, run.Revision), q.OperationID), q.AskRound)
	if q.TransitionID != "" {
		if run.CurrentPhase != q.Phase {
			return nil, phaseLeftRefusal(q, run.CurrentPhase)
		}
		return m.decideTransition(ctx, run.ID, q.TransitionID, workflowdef.TransitionActorCoordinator)
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if inputPending(vars, TransitionRequest{Actor: workflowdef.TransitionActorCoordinator}) {
		return nil, runstate.ErrTransitionPendingInput
	}
	if workflowdef.EffectiveAdvancePolicy(manifest, phase) != api.AdvanceWhenGateMetCoordinator {
		return nil, &toolrejection.ToolReject{Code: policycode.WorkflowAdvanceNotCoordinatorMode, Data: map[string]any{"phase": run.CurrentPhase}}
	}
	if from, ok := hostAutoAdvancedFromPhase(vars); ok {
		command := runstate.CommandMeta{Kind: runstate.AdvanceAlreadyCommandKind, Payload: struct{}{}}
		exit, err := m.newExit(ctx, run, from, command, runstate.SeenHostAdvance(vars), nil, "", runstate.WorkerMutation{}, 0,
			func(context.Context) (*api.WorkflowRun, int64, error) { return run, 0, nil })
		if err != nil {
			return nil, err
		}
		exit.AlreadyAdvanced = true
		return exit, nil
	}
	if run.CurrentPhase != q.Phase {
		return nil, phaseLeftRefusal(q, run.CurrentPhase)
	}
	return m.decideAdvance(ctx, run.ID, workflowdef.TransitionActorCoordinator)
}

func phaseLeftRefusal(q CoordinatorExit, now string) error {
	return &toolrejection.ToolReject{
		Code: policycode.WorkflowTransitionInactive,
		Data: map[string]any{"detail": "the run has left the phase", "phase": now, "requested": q.Phase},
	}
}

// coordinatorExitRefusal states a decision about an exit with its policy code. An
// error that decides nothing stays as it is.
func coordinatorExitRefusal(err error, q CoordinatorExit) error {
	refuse := func(code policycode.Code, data map[string]any) error {
		data["phase"] = q.Phase
		if q.TransitionID != "" {
			data["transition_id"] = q.TransitionID
		}
		return &toolrejection.ToolReject{Code: code, Data: data}
	}
	if gate, ok := runstate.IsPhaseGateUnmet(err); ok {
		return &toolrejection.ToolReject{Code: policycode.WorkflowTransitionNotArmed, Data: map[string]any{
			"phase": gate.Phase, "reason": gate.Reason, "failed_gate": gate.FailedGate,
			"failed_leaves": append([]string{}, gate.FailedLeaves...), "blocked": strings.Join(gate.FailedLeaves, ", "),
		}}
	}
	switch {
	case errors.Is(err, runstate.ErrAskWorkflowRequiresAgent):
		return askPhaseRefusal(err, map[string]any{"phase": q.Phase})
	case errors.Is(err, runstate.ErrTransitionPendingInput):
		return refuse(policycode.WorkflowFeedbackPending, map[string]any{})
	case errors.Is(err, runstate.ErrTransitionUnknown):
		return refuse(policycode.WorkflowTransitionUnknown, map[string]any{})
	case errors.Is(err, runstate.ErrTransitionActorDenied):
		return refuse(policycode.WorkflowTransitionActorDenied, map[string]any{})
	case errors.Is(err, runstate.ErrTransitionNotArmed):
		data := map[string]any{}
		var waits choiceNotArmedError
		if errors.As(err, &waits) {
			data["blocked"] = waits.when
		}
		return refuse(policycode.WorkflowTransitionNotArmed, data)
	}
	if stopped, ok := runstate.IsNotRunnable(err); ok {
		return refuse(policycode.WorkflowTransitionInactive, map[string]any{"detail": stopped.Error()})
	}
	return err
}
