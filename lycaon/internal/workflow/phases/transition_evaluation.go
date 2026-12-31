package phases

import (
	"context"
	"errors"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TransitionActorHost advances a run without a person or coordinator asking.
const TransitionActorHost = "host"

// IsEvaluationError reports whether the refusal reason means the transition
// could not be evaluated (rather than being held on a known unmet condition).
func (r TransitionReason) IsEvaluationError() bool {
	switch r {
	case ReasonEvaluationFailed, ReasonManifestUnavailable, ReasonScaffoldUnavailable:
		return true
	case ReasonNotRunnable, ReasonAskPhaseRestricted, ReasonPendingInput, ReasonGateUnmet,
		ReasonChildGateUnmet, ReasonTargetEntryUnmet, ReasonObligationHeld,
		ReasonHumanApprovalPending, ReasonChildRunOpen, ReasonTargetNotFound:
		return false
	}
	return false
}

// State is the check state the reason gives.
func (r TransitionReason) State() CheckState {
	switch r {
	case ReasonNotRunnable, ReasonAskPhaseRestricted, ReasonManifestUnavailable, ReasonScaffoldUnavailable:
		return CheckBlocked
	case ReasonPendingInput, ReasonGateUnmet, ReasonChildGateUnmet, ReasonTargetEntryUnmet,
		ReasonObligationHeld, ReasonHumanApprovalPending, ReasonChildRunOpen:
		return CheckOpen
	case ReasonTargetNotFound, ReasonEvaluationFailed:
		return CheckUnknown
	}
	return CheckUnknown
}

// TransitionCheck is one thing a transition must pass.
type TransitionCheck struct {
	Kind CheckKind
	// Subject names what was checked: a gate, obligation, condition, phase or run.
	Subject string
	State   CheckState
	// Reason is empty when the check is met.
	Reason TransitionReason
	// Dormant marks a gate whose work has not started, so it asks for nothing yet.
	Dormant bool
	refusal error
}

// Refusal is the error that stops a transition on this check, nil when met.
func (c TransitionCheck) Refusal() error { return c.refusal }

// TransitionRequest names the transition to evaluate and who asks for it.
type TransitionRequest struct {
	// ExpectedRevision is the run revision the caller acted on; zero accepts
	// the current one.
	ExpectedRevision int64
	// EdgeID selects one declared choice transition of the current phase;
	// empty is the default next step.
	EdgeID string
	Actor  string
	// AskRound reports that the asking turn runs in Ask mode.
	AskRound bool
	// Automatic reports the host advancing on settled gates rather than a
	// caller asking.
	Automatic bool
}

// TransitionEvaluation is the workflow service's answer about one transition.
type TransitionEvaluation struct {
	// Checks holds every check in evaluation order.
	Checks []TransitionCheck

	manifest workflowdef.Manifest
	vars     map[string]any
	gate     *runstate.PhaseGateUnmetError
	way      transitionWay
}

// Met reports whether the transition may be taken.
func (e TransitionEvaluation) Met() bool {
	_, refused := e.Refusal()
	return !refused && len(e.Checks) > 0
}

// Refusal is the first check that stops the transition, in evaluation order.
// Within a contiguous group of phase-gate or entry checks, a failed read
// takes precedence over an unmet gate regardless of order while each single
// check keeps its own result in Checks.
func (e TransitionEvaluation) Refusal() (TransitionCheck, bool) {
	for i, check := range e.Checks {
		if check.State == CheckMet {
			continue
		}
		if check.Kind.IsPhaseGate() || check.Kind == CheckEntry {
			for _, later := range e.Checks[i+1:] {
				if !sameGateGroup(check.Kind, later.Kind) {
					break
				}
				if later.Reason == ReasonEvaluationFailed {
					return later, true
				}
			}
		}
		return check, true
	}
	return TransitionCheck{}, false
}

func sameGateGroup(a, b CheckKind) bool {
	if a.IsPhaseGate() && b.IsPhaseGate() {
		return true
	}
	return a == CheckEntry && b == CheckEntry
}

func metCheck(kind CheckKind, subject string) TransitionCheck {
	return TransitionCheck{Kind: kind, Subject: subject, State: CheckMet}
}

func unmetCheck(kind CheckKind, subject string, reason TransitionReason, refusal error) TransitionCheck {
	return TransitionCheck{Kind: kind, Subject: subject, State: reason.State(), Reason: reason, refusal: refusal}
}

// EvaluateTransition answers whether run may take the requested transition and
// lists every check it must pass. It has no effects. The advance paths call it
// under the run's mutation guard and refuse unless the answer is met.
func (m *Service) EvaluateTransition(ctx context.Context, run *api.WorkflowRun, request TransitionRequest) TransitionEvaluation {
	if run == nil {
		return TransitionEvaluation{Checks: []TransitionCheck{unmetCheck(CheckRunStatus, "", ReasonEvaluationFailed, runstate.ErrNotFound)}}
	}
	var child childRunRead
	child.run, child.err = m.Runs.LatestChildByParentRunID(ctx, run.ID)
	evaluation := TransitionEvaluation{Checks: runChecks(run, child, request)}
	manifest, err := m.Resolver.ForRun(ctx, run)
	vars, varsErr := m.Runs.GetScaffoldVars(ctx, run.ID)
	scaffold := scaffoldCheck(run, varsErr)
	manifestSubject := workflowdef.ManifestKey(run.WorkflowID, run.WorkflowVersion)
	if err != nil {
		reason := ReasonEvaluationFailed
		var unavailable *runstate.WorkflowVersionUnavailableError
		if errors.As(err, &unavailable) {
			reason = ReasonManifestUnavailable
		}
		evaluation.Checks = append(evaluation.Checks, unmetCheck(CheckManifest, manifestSubject, reason, err), scaffold)
		return evaluation
	}
	way := resolveWay(manifest, run, request)
	evaluation.manifest, evaluation.vars, evaluation.way = manifest, vars, way
	checks := evaluation.Checks
	checks = append(checks, metCheck(CheckManifest, manifestSubject))
	checks = append(checks, way.checks(request)...)
	if way.found {
		checks = append(checks, m.askPhaseCheck(ctx, run, manifest, way, request.AskRound))
	}
	checks = append(checks, scaffold)
	if way.found && scaffold.State == CheckMet {
		checks = append(checks, inputCheck(run, vars, request))
		if way.edge != nil {
			checks = append(checks, m.choiceChecks(ctx, run, manifest, *way.edge, vars)...)
			checks = append(checks, m.entryChecks(ctx, run, manifest, way.target, vars, true)...)
		} else {
			gates, rejection := m.phaseGateChecks(ctx, run, manifest, vars)
			evaluation.gate = rejection
			checks = append(checks, gates...)
			checks = append(checks, m.entryChecks(ctx, run, manifest, way.target, vars, false)...)
		}
	}
	evaluation.Checks = checks
	return evaluation
}

// transitionWay is the route a request takes out of the run's current phase.
type transitionWay struct {
	// target is the phase the route enters, empty when it completes the run.
	target string
	// edge is the declared choice transition, nil for the default advance.
	edge  *workflowdef.PhaseTransitionDef
	found bool
	// subject names the route in its checks.
	subject string
}

func resolveWay(manifest workflowdef.Manifest, run *api.WorkflowRun, request TransitionRequest) transitionWay {
	current, known := manifest.PhaseByID(run.CurrentPhase)
	if edgeID := strings.TrimSpace(request.EdgeID); edgeID != "" {
		for i := range current.Transitions {
			edge := &current.Transitions[i]
			if edge.ID == edgeID {
				_, declared := manifest.PhaseByID(edge.To)
				return transitionWay{target: edge.To, edge: edge, found: declared, subject: edgeID}
			}
		}
		return transitionWay{subject: edgeID}
	}
	if !known || current.Terminal {
		return transitionWay{subject: run.CurrentPhase}
	}
	next, ok := manifest.ResolveAdvanceTargetForRun(run, run.CurrentPhase)
	if !ok {
		return transitionWay{found: true, subject: run.CurrentPhase}
	}
	_, declared := manifest.PhaseByID(next)
	return transitionWay{target: next, found: declared, subject: next}
}

// checks verifies that the route exists and that the actor may take it.
func (w transitionWay) checks(request TransitionRequest) []TransitionCheck {
	if !w.found {
		return []TransitionCheck{unmetCheck(CheckTarget, w.subject, ReasonTargetNotFound, runstate.ErrTransitionUnknown)}
	}
	checks := []TransitionCheck{metCheck(CheckTarget, w.subject)}
	if w.edge == nil {
		return checks
	}
	switch {
	case workflowdef.TransitionActorAllowed(*w.edge, request.Actor):
		return append(checks, metCheck(CheckActor, w.subject))
	case workflowdef.TransitionActorAllowed(*w.edge, workflowdef.TransitionActorHuman):
		return append(checks, unmetCheck(CheckActor, w.subject, ReasonHumanApprovalPending, runstate.ErrTransitionActorDenied))
	default:
		return []TransitionCheck{unmetCheck(CheckTarget, w.subject, ReasonTargetNotFound, runstate.ErrTransitionActorDenied)}
	}
}

func scaffoldCheck(run *api.WorkflowRun, err error) TransitionCheck {
	if err == nil {
		return metCheck(CheckScaffold, run.ID)
	}
	reason := ReasonEvaluationFailed
	if errors.Is(err, runstate.ErrScaffoldUnavailable) {
		reason = ReasonScaffoldUnavailable
	}
	return unmetCheck(CheckScaffold, run.ID, reason, err)
}
