package phases

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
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
// person may advance a paused run; a coordinator, a choice, or the host may not.
func runChecks(run *api.WorkflowRun, child childRunRead, request TransitionRequest) []TransitionCheck {
	var checks []TransitionCheck
	if request.ExpectedRevision > 0 {
		revision := metCheck(CheckRevision, run.ID)
		if err := runstate.VerifyRevision(run, request.ExpectedRevision); err != nil {
			revision = unmetCheck(CheckRevision, run.ID, ReasonEvaluationFailed, err)
		}
		checks = append(checks, revision)
	}
	notRunnable := &runstate.NotRunnableError{RunID: run.ID, Status: run.Status, Reason: string(run.Status)}
	status := metCheck(CheckRunStatus, run.ID)
	runnable := run.Status == api.WorkflowRunStatusRunning
	if request.Actor == workflowdef.TransitionActorHuman && request.EdgeID == "" {
		runnable = run.Status.IsControllable()
	}
	// A parent paused on its open child is held by that child, not by its status.
	if !runnable && (run.Status != api.WorkflowRunStatusPausedOnChild || !child.open()) {
		status = unmetCheck(CheckRunStatus, run.ID, ReasonNotRunnable, notRunnable)
	}
	checks = append(checks, status)
	switch {
	case child.err != nil:
		checks = append(checks, unmetCheck(CheckChildRun, run.ID, ReasonEvaluationFailed, child.err))
	case child.open():
		checks = append(checks, unmetCheck(CheckChildRun, child.run.ID, ReasonChildRunOpen, notRunnable))
	case child.run != nil:
		checks = append(checks, metCheck(CheckChildRun, child.run.ID))
	}
	return checks
}

func (m *Service) askPhaseCheck(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, way transitionWay, askRound bool) TransitionCheck {
	err := m.checkAskPhase(ctx, run, manifest, way.target, askRound)
	switch {
	case err == nil:
		return metCheck(CheckAskPhase, way.subject)
	case errors.Is(err, runstate.ErrAskWorkflowRequiresAgent):
		return unmetCheck(CheckAskPhase, way.subject, ReasonAskPhaseRestricted, err)
	default:
		return unmetCheck(CheckAskPhase, way.subject, ReasonEvaluationFailed, err)
	}
}

// inputPending reports whether an unanswered question stops this actor's
// transition. A person may advance past a phase question; a coordinator may
// not, and a declared choice waits for the answer whoever takes it. Host
// advancement settles on gates alone.
func inputPending(vars map[string]any, request TransitionRequest) bool {
	if request.Automatic {
		return false
	}
	question := scaffoldvars.HasPendingUserInput(vars)
	if request.EdgeID != "" {
		return question
	}
	return runstate.RequestPending(vars) || question && request.Actor == workflowdef.TransitionActorCoordinator
}

func inputCheck(run *api.WorkflowRun, vars map[string]any, request TransitionRequest) TransitionCheck {
	if inputPending(vars, request) {
		return unmetCheck(CheckUserInput, run.SessionID, ReasonPendingInput, runstate.ErrTransitionPendingInput)
	}
	return metCheck(CheckUserInput, run.SessionID)
}

// choiceNotArmedError names the condition that a declared choice waits for.
type choiceNotArmedError struct{ when string }

func (e choiceNotArmedError) Error() string {
	return runstate.ErrTransitionNotArmed.Error() + ": " + e.when
}

func (e choiceNotArmedError) Unwrap() error { return runstate.ErrTransitionNotArmed }

// choiceChecks verifies a declared choice transition's own condition. A choice
// leaves the phase without its completion gates.
func (m *Service) choiceChecks(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, edge workflowdef.PhaseTransitionDef, vars map[string]any) []TransitionCheck {
	when := strings.TrimSpace(edge.When)
	if when == "" {
		return nil
	}
	armed, err := m.evaluateChoiceWhen(ctx, run, manifest, when, vars)
	switch {
	case err != nil:
		return []TransitionCheck{unmetCheck(CheckEntry, when, ReasonEvaluationFailed, err)}
	case !armed:
		return []TransitionCheck{unmetCheck(CheckEntry, when, ReasonTargetEntryUnmet, choiceNotArmedError{when: when})}
	default:
		return []TransitionCheck{metCheck(CheckEntry, when)}
	}
}

func (m *Service) evaluateChoiceWhen(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, when string, vars map[string]any) (bool, error) {
	var sess *api.Session
	if m.Sessions != nil {
		var err error
		if sess, err = m.Sessions.Get(ctx, run.SessionID); err != nil {
			return false, fmt.Errorf("read session for workflow choice: %w", err)
		}
	}
	ec := conditions.EvalContextFromRun(ctx, sess, run, vars)
	ec.PhaseDeclaresHumanApproval = declaresHumanApproval(manifest, run.CurrentPhase)
	if m.Registry == nil {
		return false, nil
	}
	node, err := m.Registry.ParseExpression(when)
	if err != nil {
		return false, err
	}
	return m.Registry.EvaluateExpression(node, ec)
}

// phaseGateChecks evaluates what the current phase needs to complete. The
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
	checks := make([]TransitionCheck, 0, len(leaves)+1)
	for _, leaf := range leaves {
		leafRefusal := refusal
		if err != nil && leaf.Err == nil && !leaf.Met {
			leafRefusal = gateRejection(run.CurrentPhase, workflowgates.GateCheckResult{
				Reason: leaf.Name, FailedGate: leaf.Name, FailedLeaves: []string{leaf.Name},
			})
		}
		checks = append(checks, gateLeafCheck(run, def, leaf, leafRefusal))
	}
	if def.TopologyBound() {
		topology := metCheck(CheckObligation, TopologyObligation)
		switch {
		case err != nil:
			topology = unmetCheck(CheckObligation, TopologyObligation, ReasonEvaluationFailed, err)
		case !met:
			topology = unmetCheck(CheckObligation, TopologyObligation, ReasonObligationHeld, refusal)
		}
		checks = append(checks, topology)
	}
	return checks, rejection
}

func gateLeafCheck(run *api.WorkflowRun, def workflowdef.PhaseDef, leaf workflowgates.GateLeaf, refusal error) TransitionCheck {
	kind, subject, reason := CheckGate, leaf.Name, ReasonGateUnmet
	if workflowdef.RunHasParent(run) && strings.TrimSpace(def.ChildCompleteWhen) != "" {
		reason = ReasonChildGateUnmet
	}
	if obligation, ok := workflowdef.ObligationKindFromGateLeaf(leaf.Name); ok {
		kind, subject, reason = CheckObligation, obligation, ReasonObligationHeld
	} else if leaf.Name == humanApprovalGate {
		kind, reason = CheckHumanApproval, ReasonHumanApprovalPending
	}
	var check TransitionCheck
	switch {
	case leaf.Err != nil:
		check = unmetCheck(kind, subject, ReasonEvaluationFailed, leaf.Err)
	case !leaf.Met:
		check = unmetCheck(kind, subject, reason, refusal)
	default:
		check = metCheck(kind, subject)
	}
	check.Dormant = leaf.Dormant
	return check
}

func gateRejection(phase string, result workflowgates.GateCheckResult) *runstate.PhaseGateUnmetError {
	return &runstate.PhaseGateUnmetError{
		Phase:        phase,
		Reason:       result.Reason,
		FailedGate:   result.FailedGate,
		FailedLeaves: append([]string(nil), result.FailedLeaves...),
	}
}

// PhaseGate is one declared gate and its check.
type PhaseGate struct {
	ID string
	TransitionCheck
}

// declaredLeafChecks gives each named gate of def its own check, whether or not
// another gate of the phase holds.
func (m *Service) declaredLeafChecks(ctx context.Context, run *api.WorkflowRun, def workflowdef.PhaseDef, vars map[string]any, names []string) []PhaseGate {
	leaves := m.gateEvaluator().GateLeaves(ctx, def, run, vars, names)
	checks := make([]PhaseGate, 0, len(leaves))
	for _, leaf := range leaves {
		refusal := gateRejection(def.ID, workflowgates.GateCheckResult{Reason: leaf.Name, FailedGate: leaf.Name, FailedLeaves: []string{leaf.Name}})
		checks = append(checks, PhaseGate{ID: leaf.Name, TransitionCheck: gateLeafCheck(run, def, leaf, refusal)})
	}
	return checks
}

// PhaseGates evaluates every gate def declares for run, in declared order.
func (m *Service) PhaseGates(ctx context.Context, run *api.WorkflowRun, def workflowdef.PhaseDef, vars map[string]any) []PhaseGate {
	return m.declaredLeafChecks(ctx, run, def, vars, def.Gates)
}

// entryChecks evaluates the target phase's entry condition over the variables
// the run would enter the target phase with. On a choice route, leaving-phase
// gates stay skipped and target proofs are cleared just as FireTransition does.
func (m *Service) entryChecks(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, target string, vars map[string]any, choiceEntry bool) []TransitionCheck {
	def, ok := manifest.PhaseByID(target)
	if !ok {
		return nil
	}
	when := strings.TrimSpace(def.EntryWhen)
	if when == "" {
		return nil
	}
	var leaving map[string]any
	if choiceEntry {
		leaving = clearChoiceEntryProofs(runstate.DeepCloneVars(vars), def)
	} else {
		leaving = runstate.RecordGateFailure(runstate.DeepCloneVars(vars), nil)
		if previous, ok := manifest.PhaseForRun(run, run.CurrentPhase); ok {
			leaving = stampPhaseGatesOnLeave(leaving, previous)
		}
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
			checks = append(checks, unmetCheck(CheckEntry, leaf.Name, ReasonEvaluationFailed, leaf.Err))
		case !leaf.Met:
			leafRefusal := refusal
			if err != nil {
				leafRefusal = gateRejection(run.CurrentPhase, workflowgates.GateCheckResult{
					Reason: leaf.Name, FailedGate: leaf.Name, FailedLeaves: []string{leaf.Name},
				})
			}
			checks = append(checks, unmetCheck(CheckEntry, leaf.Name, ReasonTargetEntryUnmet, leafRefusal))
		default:
			checks = append(checks, metCheck(CheckEntry, leaf.Name))
		}
	}
	return checks
}

// ObligationChecks gives every obligation the run's current phase declares and
// gates on its own check. An obligation holds the phase whatever its other
// gates say.
func (m *Service) ObligationChecks(ctx context.Context, run *api.WorkflowRun) ([]TransitionCheck, error) {
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	// Child completion gates can differ. The host still owes every
	// obligation declared when the phase was entered.
	def, ok := manifest.PhaseByID(run.CurrentPhase)
	if !ok {
		return nil, &workflowdef.PhaseMissingError{WorkflowID: run.WorkflowID, Version: run.WorkflowVersion, Phase: run.CurrentPhase}
	}
	if !def.MayHostHold() {
		return nil, nil
	}
	var leaves []string
	for _, obligation := range def.OnEnter.Obligations {
		if leaf := workflowdef.ObligationGateLeaf(obligation.Kind); workflowdef.PhaseHasGate(def, leaf) {
			leaves = append(leaves, leaf)
		}
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		var checks []TransitionCheck
		if def.TopologyBound() {
			checks = append(checks, unmetCheck(CheckObligation, TopologyObligation, ReasonEvaluationFailed, err))
		}
		for _, leaf := range leaves {
			checks = append(checks, gateLeafCheck(run, def, workflowgates.GateLeaf{Name: leaf, Err: err}, nil))
		}
		return checks, nil
	}
	var checks []TransitionCheck
	for _, gate := range m.declaredLeafChecks(ctx, run, def, vars, leaves) {
		checks = append(checks, gate.TransitionCheck)
	}
	if def.TopologyBound() {
		gates, _ := m.phaseGateChecks(ctx, run, manifest, vars)
		for _, check := range gates {
			if check.Kind == CheckObligation && check.Subject == TopologyObligation {
				checks = append(checks, check)
			}
		}
	}
	return checks, nil
}
