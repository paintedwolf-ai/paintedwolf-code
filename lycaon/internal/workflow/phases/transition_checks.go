package phases

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/scaffoldvars"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	humanApprovalGate = "human_approval"
	// TopologyObligation is the obligation kind of a phase whose topology legs
	// the host dispatches and settles.
	TopologyObligation = "topology"
)

// childRunRead is the run's latest child as one evaluation read it.
type childRunRead struct {
	run *api.WorkflowRun
	err error
}

func (c childRunRead) open() bool {
	return c.err == nil && c.run != nil && !c.run.Status.IsTerminal()
}

// runChecks verifies the run itself: its revision, status, and child run. A
// person may advance a paused run; a choice or the host may not.
func runChecks(run *api.WorkflowRun, child childRunRead, request TransitionRequest, choice bool) []TransitionCheck {
	var checks []TransitionCheck
	if request.ExpectedRevision > 0 {
		revision := metCheck(CheckRevision, ScopeHost, run.CurrentPhase, run.ID)
		if err := runstate.VerifyRevision(run, request.ExpectedRevision); err != nil {
			revision = unmetCheck(CheckRevision, ScopeHost, run.CurrentPhase, run.ID, ReasonEvaluationFailed, err)
		}
		checks = append(checks, revision)
	}
	notRunnable := &runstate.NotRunnableError{RunID: run.ID, Status: run.Status, Reason: string(run.Status)}
	status := metCheck(CheckRunStatus, ScopeHost, run.CurrentPhase, run.ID)
	runnable := run.Status == api.WorkflowRunStatusRunning
	if !request.Automatic && !choice {
		runnable = run.Status.IsControllable()
	}
	// A parent paused on its open child is held by that child, not by its status.
	if !runnable && (run.Status != api.WorkflowRunStatusPausedOnChild || !child.open()) {
		status = unmetCheck(CheckRunStatus, ScopeHost, run.CurrentPhase, run.ID, ReasonNotRunnable, notRunnable)
	}
	checks = append(checks, status)
	switch {
	case child.err != nil:
		checks = append(checks, unmetCheck(CheckChildRun, ScopeChildRun, run.CurrentPhase, run.ID, ReasonEvaluationFailed, child.err))
	case child.open():
		checks = append(checks, unmetCheck(CheckChildRun, ScopeChildRun, run.CurrentPhase, child.run.ID, ReasonChildRunOpen, notRunnable))
	case child.run != nil:
		checks = append(checks, metCheck(CheckChildRun, ScopeChildRun, run.CurrentPhase, child.run.ID))
	}
	return checks
}

func (m *Service) askPhaseCheck(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, way transitionWay, askRound bool) (TransitionCheck, api.SessionMode) {
	target := way.entersPhase()
	mode, err := m.askPhaseMode(ctx, run, manifest, target, askRound)
	switch {
	case err == nil:
		return metCheck(CheckAskPhase, ScopeHost, run.CurrentPhase, way.target), mode
	case errors.Is(err, runstate.ErrAskWorkflowRequiresAgent):
		return unmetCheck(CheckAskPhase, ScopeHost, run.CurrentPhase, way.target, ReasonAskPhaseRestricted, err), mode
	default:
		return unmetCheck(CheckAskPhase, ScopeHost, run.CurrentPhase, way.target, ReasonEvaluationFailed, err), mode
	}
}

// inputPending reports whether an unanswered question stops this actor's
// transition. A person may advance past a phase question; a coordinator may
// not, and a declared choice waits for the answer whoever takes it. Host
// advancement settles on gates alone.
func inputPending(vars map[string]any, actor string, choice, automatic bool) bool {
	if automatic {
		return false
	}
	question := scaffoldvars.HasPendingUserInput(vars)
	if choice {
		return question
	}
	return runstate.RequestPending(vars) || question && actor == workflowdef.TransitionActorCoordinator
}

func inputCheck(run *api.WorkflowRun, vars map[string]any, request TransitionRequest, way transitionWay) TransitionCheck {
	if inputPending(vars, request.Actor, way.edge != nil, request.Automatic) {
		return unmetCheck(CheckUserInput, ScopeHost, run.CurrentPhase, run.SessionID, ReasonPendingInput, runstate.ErrTransitionPendingInput)
	}
	return metCheck(CheckUserInput, ScopeHost, run.CurrentPhase, run.SessionID)
}

// choiceChecks verifies a declared choice transition's own condition. A choice
// leaves the phase without its completion gates.
func (m *Service) choiceChecks(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, edge workflowdef.PhaseTransitionDef, vars map[string]any) []TransitionCheck {
	when := strings.TrimSpace(edge.When)
	if when == "" {
		return nil
	}
	armed, err := m.ChoiceTransitionArmed(ctx, run, manifest, edge, vars)
	switch {
	case err != nil:
		return []TransitionCheck{unmetCheck(CheckEntry, ScopeEntry, edge.To, when, ReasonEvaluationFailed, err)}
	case !armed:
		return []TransitionCheck{unmetCheck(CheckEntry, ScopeEntry, edge.To, when, ReasonTargetEntryUnmet, runstate.ErrTransitionNotArmed)}
	default:
		return []TransitionCheck{metCheck(CheckEntry, ScopeEntry, edge.To, when)}
	}
}

// phaseGateChecks evaluates the current phase's gates and obligations. The
// returned rejection is what a refused advance records, nil when gates pass or
// could not be read.
func (m *Service) phaseGateChecks(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, vars map[string]any) ([]TransitionCheck, *runstate.PhaseGateUnmetError) {
	def, ok := manifest.PhaseForRun(run, run.CurrentPhase)
	if !ok {
		return nil, nil
	}
	met, result, err := m.gateEvaluator().PhaseGateMet(ctx, manifest, run, vars)
	var rejection *runstate.PhaseGateUnmetError
	refusal := err
	if err == nil && !met {
		rejection = gateRejection(run.CurrentPhase, result)
		refusal = rejection
	}
	leaves := result.Leaves
	if len(leaves) == 0 && !met {
		leaves = []workflowgates.GateLeaf{{Name: strings.TrimSpace(def.CompleteWhen), Err: err}}
	}
	childContract := workflowdef.RunHasParent(run) && strings.TrimSpace(def.ChildCompleteWhen) != ""
	checks := make([]TransitionCheck, 0, len(leaves)+1)
	for _, leaf := range leaves {
		checks = append(checks, gateLeafCheck(def, leaf, childContract, refusal))
	}
	if def.TopologyBound() {
		topology := metCheck(CheckObligation, ScopeObligation, def.ID, TopologyObligation)
		switch {
		case err != nil:
			topology = unmetCheck(CheckObligation, ScopeObligation, def.ID, TopologyObligation, ReasonEvaluationFailed, err)
		case !met:
			topology = unmetCheck(CheckObligation, ScopeObligation, def.ID, TopologyObligation, ReasonObligationHeld, refusal)
		}
		checks = append(checks, topology)
	}
	return checks, rejection
}

func gateLeafCheck(def workflowdef.PhaseDef, leaf workflowgates.GateLeaf, childContract bool, refusal error) TransitionCheck {
	kind, scope, subject, reason := CheckGate, ScopePhase, leaf.Name, ReasonGateUnmet
	if childContract {
		scope, reason = ScopeChildRun, ReasonChildGateUnmet
	}
	if obligation, ok := workflowdef.ObligationKindFromGateLeaf(leaf.Name); ok {
		kind, scope, subject, reason = CheckObligation, ScopeObligation, obligation, ReasonObligationHeld
	} else if leaf.Name == humanApprovalGate {
		kind, subject, reason = CheckHumanApproval, def.ID, ReasonHumanApprovalPending
	}
	switch {
	case leaf.Err != nil:
		return unmetCheck(kind, scope, def.ID, subject, ReasonEvaluationFailed, leaf.Err)
	case !leaf.Met:
		return unmetCheck(kind, scope, def.ID, subject, reason, refusal)
	default:
		return metCheck(kind, scope, def.ID, subject)
	}
}

func gateRejection(phase string, result workflowgates.GateCheckResult) *runstate.PhaseGateUnmetError {
	return &runstate.PhaseGateUnmetError{
		Phase:        phase,
		Reason:       result.Reason,
		FailedGate:   result.FailedGate,
		FailedLeaves: append([]string(nil), result.FailedLeaves...),
	}
}

// entryChecks evaluates the target phase's entry condition over the variables
// the run would leave its current phase with.
func (m *Service) entryChecks(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, target string, vars map[string]any) []TransitionCheck {
	def, ok := manifest.PhaseByID(target)
	if !ok {
		return nil
	}
	when := strings.TrimSpace(def.EntryWhen)
	if when == "" {
		return nil
	}
	leaving := runstate.RecordGateFailure(runstate.DeepCloneVars(vars), nil)
	if previous, ok := manifest.PhaseForRun(run, run.CurrentPhase); ok {
		leaving = stampPhaseGatesOnLeave(leaving, previous)
	}
	result := workflowgates.GateCheckResult{Reason: when, FailedGate: when, FailedLeaves: []string{when}, Leaves: []workflowgates.GateLeaf{{Name: when}}}
	met := false
	var err error
	if evaluator, ok := m.gateEvaluator().(workflowgates.ExpressionEvaluator); ok {
		met, result, err = evaluator.ExpressionMet(ctx, when, def, run, leaving)
	}
	var refusal error
	switch {
	case err != nil:
		refusal = err
	case !met:
		refusal = gateRejection(run.CurrentPhase, result)
	}
	leaves := result.Leaves
	if len(leaves) == 0 {
		leaves = []workflowgates.GateLeaf{{Name: when, Met: met, Err: err}}
	}
	checks := make([]TransitionCheck, 0, len(leaves))
	for _, leaf := range leaves {
		switch {
		case leaf.Err != nil:
			checks = append(checks, unmetCheck(CheckEntry, ScopeEntry, def.ID, leaf.Name, ReasonEvaluationFailed, leaf.Err))
		case !leaf.Met:
			checks = append(checks, unmetCheck(CheckEntry, ScopeEntry, def.ID, leaf.Name, ReasonTargetEntryUnmet, refusal))
		default:
			checks = append(checks, metCheck(CheckEntry, ScopeEntry, def.ID, leaf.Name))
		}
	}
	return checks
}

// ObligationChecks evaluates the obligations that hold run's current phase.
func (m *Service) ObligationChecks(ctx context.Context, run *api.WorkflowRun) ([]TransitionCheck, error) {
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, ok := manifest.PhaseForRun(run, run.CurrentPhase)
	if !ok || !def.MayHostHold() {
		return nil, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	checks, _ := m.phaseGateChecks(ctx, run, manifest, vars)
	var obligations []TransitionCheck
	for _, check := range checks {
		if check.Kind == CheckObligation {
			obligations = append(obligations, check)
		}
	}
	return obligations, nil
}
