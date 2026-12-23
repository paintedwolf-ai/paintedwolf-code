package phases

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TransitionTargetComplete is the reserved target of the transition that ends a
// run from its last non-terminal phase.
const TransitionTargetComplete = "complete"

// TransitionActorHost advances a run without a person or coordinator asking.
const TransitionActorHost = "host"

// CheckState is what one transition check found.
type CheckState string

const (
	CheckBlocked CheckState = "blocked"
	CheckUnknown CheckState = "unknown"
	CheckOpen    CheckState = "open"
	CheckMet     CheckState = "met"
)

// checkStatePrecedence orders states from worst to best.
var checkStatePrecedence = []CheckState{CheckBlocked, CheckUnknown, CheckOpen, CheckMet}

// TransitionReason says why a check is not met.
type TransitionReason string

const (
	ReasonNotRunnable          TransitionReason = "not_runnable"
	ReasonAskPhaseRestricted   TransitionReason = "ask_phase_restricted"
	ReasonManifestUnavailable  TransitionReason = "manifest_unavailable"
	ReasonScaffoldUnavailable  TransitionReason = "scaffold_unavailable"
	ReasonPendingInput         TransitionReason = "pending_input"
	ReasonGateUnmet            TransitionReason = "gate_unmet"
	ReasonChildGateUnmet       TransitionReason = "child_gate_unmet"
	ReasonTargetEntryUnmet     TransitionReason = "target_entry_unmet"
	ReasonObligationHeld       TransitionReason = "obligation_held"
	ReasonHumanApprovalPending TransitionReason = "human_approval_pending"
	ReasonChildRunOpen         TransitionReason = "child_run_open"
	ReasonTargetNotFound       TransitionReason = "target_not_found"
	ReasonEvaluationFailed     TransitionReason = "evaluation_failed"
)

type reasonState struct {
	reason TransitionReason
	state  CheckState
}

// transitionReasons lists every reason in precedence order with the state it gives.
var transitionReasons = []reasonState{
	{ReasonNotRunnable, CheckBlocked},
	{ReasonAskPhaseRestricted, CheckBlocked},
	{ReasonManifestUnavailable, CheckBlocked},
	{ReasonScaffoldUnavailable, CheckBlocked},
	{ReasonPendingInput, CheckOpen},
	{ReasonGateUnmet, CheckOpen},
	{ReasonChildGateUnmet, CheckOpen},
	{ReasonTargetEntryUnmet, CheckOpen},
	{ReasonObligationHeld, CheckOpen},
	{ReasonHumanApprovalPending, CheckOpen},
	{ReasonChildRunOpen, CheckOpen},
	{ReasonTargetNotFound, CheckUnknown},
	{ReasonEvaluationFailed, CheckUnknown},
}

// AllTransitionReasons returns every reason in precedence order.
func AllTransitionReasons() []TransitionReason {
	out := make([]TransitionReason, 0, len(transitionReasons))
	for _, row := range transitionReasons {
		out = append(out, row.reason)
	}
	return out
}

func reasonRank(reason TransitionReason) int {
	return slices.IndexFunc(transitionReasons, func(row reasonState) bool { return row.reason == reason })
}

// State is the check state the reason gives.
func (r TransitionReason) State() CheckState {
	if rank := reasonRank(r); rank >= 0 {
		return transitionReasons[rank].state
	}
	return CheckUnknown
}

// CheckScope is the part of the workflow a check belongs to.
type CheckScope string

const (
	ScopePhase      CheckScope = "phase"
	ScopeChildRun   CheckScope = "child_run"
	ScopeEntry      CheckScope = "entry"
	ScopeObligation CheckScope = "obligation"
	ScopeHost       CheckScope = "host"
)

// CheckKind names what a check looks at. With its subject it identifies the
// check whatever state it is in.
type CheckKind string

const (
	CheckRevision      CheckKind = "revision"
	CheckRunStatus     CheckKind = "run_status"
	CheckChildRun      CheckKind = "child_run"
	CheckManifest      CheckKind = "manifest"
	CheckTarget        CheckKind = "target"
	CheckActor         CheckKind = "actor"
	CheckAskPhase      CheckKind = "ask_phase"
	CheckScaffold      CheckKind = "scaffold"
	CheckUserInput     CheckKind = "user_input"
	CheckGate          CheckKind = "gate"
	CheckHumanApproval CheckKind = "human_approval"
	CheckObligation    CheckKind = "obligation"
	CheckEntry         CheckKind = "entry"
)

// TransitionCheck is one thing a transition must pass.
type TransitionCheck struct {
	Kind    CheckKind
	Scope   CheckScope
	Phase   string
	Subject string
	State   CheckState
	// Reason is empty when the check is met.
	Reason TransitionReason
	// refusal is the error the advance path returns when this check stops it.
	refusal error
}

// Refusal is the error that stops a transition on this check, nil when met.
func (c TransitionCheck) Refusal() error { return c.refusal }

// ofPhaseGates reports whether the check is one of the current phase's gates.
func (c TransitionCheck) ofPhaseGates() bool {
	return c.Kind == CheckGate || c.Kind == CheckHumanApproval || c.Kind == CheckObligation
}

// TransitionRequest names the transition to evaluate and who asks for it.
type TransitionRequest struct {
	// ExpectedRevision is the run revision the caller acted on; zero accepts
	// the current one.
	ExpectedRevision int64
	// Target is a phase, TransitionTargetComplete, or empty for the default
	// next step.
	Target string
	// EdgeID selects one declared choice transition of the current phase.
	EdgeID string
	Actor  string
	// AskRound reports that the asking turn runs in Ask mode.
	AskRound bool
	// Automatic reports the host advancing on settled gates rather than a
	// caller asking.
	Automatic bool
}

// TransitionBasis is the run, route, authority and variables an evaluation
// used. Evidence it read elsewhere shows in its checks.
type TransitionBasis struct {
	RunID           string
	WorkflowID      string
	WorkflowVersion string
	Revision        int64
	Status          api.WorkflowRunStatus
	Phase           string
	Target          string
	EdgeID          string
	Actor           string
	Automatic       bool
	Mode            api.SessionMode
	VariablesDigest string
}

// TransitionEvaluation is the workflow service's answer about one transition.
type TransitionEvaluation struct {
	State CheckState
	// Reason is the first unmet check's reason at State, empty when met.
	Reason TransitionReason
	// Checks holds every check in evaluation order; it is never empty.
	Checks []TransitionCheck
	Basis  TransitionBasis

	manifest  workflowdef.Manifest
	vars      map[string]any
	gate      *runstate.PhaseGateUnmetError
	completes bool
}

// Met reports whether the transition may be taken.
func (e TransitionEvaluation) Met() bool { return e.State == CheckMet }

// refusal is the first check that stops the transition, in evaluation order.
func (e TransitionEvaluation) refusal() (TransitionCheck, bool) {
	for _, check := range e.Checks {
		if check.State != CheckMet {
			return check, true
		}
	}
	return TransitionCheck{}, false
}

// settle derives the transition's state and reason from its checks.
func (e *TransitionEvaluation) settle() {
	e.State, e.Reason = CheckUnknown, ReasonEvaluationFailed
	if len(e.Checks) == 0 {
		return
	}
	for _, state := range checkStatePrecedence {
		best := -1
		found := false
		for _, check := range e.Checks {
			if check.State != state {
				continue
			}
			found = true
			if rank := reasonRank(check.Reason); best < 0 || rank < best {
				best = rank
			}
		}
		if !found {
			continue
		}
		e.State, e.Reason = state, ""
		if state != CheckMet {
			e.Reason = transitionReasons[best].reason
		}
		return
	}
}

func metCheck(kind CheckKind, scope CheckScope, phase, subject string) TransitionCheck {
	return TransitionCheck{Kind: kind, Scope: scope, Phase: phase, Subject: subject, State: CheckMet}
}

func unmetCheck(kind CheckKind, scope CheckScope, phase, subject string, reason TransitionReason, refusal error) TransitionCheck {
	return TransitionCheck{Kind: kind, Scope: scope, Phase: phase, Subject: subject, State: reason.State(), Reason: reason, refusal: refusal}
}

// EvaluateTransition answers whether run may take the requested transition and
// lists every check it must pass. It has no effects. The advance paths call it
// under the run's mutation guard and refuse unless the answer is met.
func (m *Service) EvaluateTransition(ctx context.Context, run *api.WorkflowRun, request TransitionRequest) TransitionEvaluation {
	evaluation := TransitionEvaluation{Basis: TransitionBasis{Actor: request.Actor, Automatic: request.Automatic}}
	if run == nil {
		evaluation.Checks = []TransitionCheck{unmetCheck(CheckRunStatus, ScopeHost, "", "", ReasonEvaluationFailed, runstate.ErrNotFound)}
		evaluation.settle()
		return evaluation
	}
	basis := &evaluation.Basis
	basis.RunID, basis.WorkflowID, basis.WorkflowVersion = run.ID, run.WorkflowID, run.WorkflowVersion
	basis.Revision, basis.Status, basis.Phase = run.Revision, run.Status, run.CurrentPhase
	basis.Target, basis.EdgeID = request.Target, request.EdgeID

	var child childRunRead
	child.run, child.err = m.Runs.LatestChildByParentRunID(ctx, run.ID)
	manifest, err := m.Resolver.ForRun(ctx, run)
	manifestSubject := workflowdef.ManifestKey(run.WorkflowID, run.WorkflowVersion)
	if err != nil {
		reason := ReasonEvaluationFailed
		var unavailable *runstate.WorkflowVersionUnavailableError
		if errors.As(err, &unavailable) {
			reason = ReasonManifestUnavailable
		}
		_, varsErr := m.Runs.GetScaffoldVars(ctx, run.ID)
		evaluation.Checks = append(runChecks(run, child, request, request.EdgeID != ""),
			unmetCheck(CheckManifest, ScopeHost, run.CurrentPhase, manifestSubject, reason, err), scaffoldCheck(run, varsErr))
		evaluation.settle()
		return evaluation
	}
	vars, varsErr := m.Runs.GetScaffoldVars(ctx, run.ID)
	evaluation.manifest = manifest
	evaluation.vars = vars
	if varsErr == nil {
		basis.VariablesDigest, varsErr = variablesDigest(vars)
	}
	scaffold := scaffoldCheck(run, varsErr)

	// A target reached in more than one way is as reachable as its best way.
	best := evaluation
	for i, way := range transitionWays(manifest, run, request) {
		candidate := evaluation
		candidate.Checks = append(runChecks(run, child, request, way.edge != nil || request.EdgeID != ""),
			metCheck(CheckManifest, ScopeHost, run.CurrentPhase, manifestSubject))
		m.evaluateWay(ctx, &candidate, run, request, way, scaffold)
		if i == 0 || slices.Index(checkStatePrecedence, candidate.State) > slices.Index(checkStatePrecedence, best.State) {
			best = candidate
		}
	}
	return best
}

// evaluateWay adds one route's checks to evaluation and settles it.
func (m *Service) evaluateWay(
	ctx context.Context,
	evaluation *TransitionEvaluation,
	run *api.WorkflowRun,
	request TransitionRequest,
	way transitionWay,
	scaffold TransitionCheck,
) {
	evaluation.Basis.Target, evaluation.Basis.EdgeID = way.target, way.edgeID()
	evaluation.completes = way.completes
	checks := evaluation.Checks
	checks = append(checks, way.checks(run, request)...)
	if way.found {
		ask, mode := m.askPhaseCheck(ctx, run, evaluation.manifest, way, request.AskRound)
		evaluation.Basis.Mode = mode
		checks = append(checks, ask)
	}
	checks = append(checks, scaffold)
	if way.found && scaffold.State == CheckMet {
		checks = append(checks, inputCheck(run, evaluation.vars, request, way))
		if way.edge != nil {
			checks = append(checks, m.choiceChecks(ctx, run, evaluation.manifest, *way.edge, evaluation.vars)...)
		} else {
			gates, rejection := m.phaseGateChecks(ctx, run, evaluation.manifest, evaluation.vars)
			evaluation.gate = rejection
			checks = append(checks, gates...)
			checks = append(checks, m.entryChecks(ctx, run, evaluation.manifest, way.entersPhase(), evaluation.vars)...)
		}
	}
	evaluation.Checks = checks
	evaluation.settle()
}

// transitionWay is one route from the run's current phase to a target.
type transitionWay struct {
	target string
	// edge is the declared choice transition, nil for the default advance.
	edge *workflowdef.PhaseTransitionDef
	// completes ends the run instead of entering target.
	completes bool
	found     bool
}

func (w transitionWay) edgeID() string {
	if w.edge == nil {
		return ""
	}
	return w.edge.ID
}

// entersPhase is the phase the route enters, empty when it completes the run.
func (w transitionWay) entersPhase() string {
	if w.completes {
		return ""
	}
	return w.target
}

// transitionWays resolves every route the request can mean. A request that
// names nothing reachable gives one route that was not found.
func transitionWays(manifest workflowdef.Manifest, run *api.WorkflowRun, request TransitionRequest) []transitionWay {
	target, edgeID := strings.TrimSpace(request.Target), strings.TrimSpace(request.EdgeID)
	current, known := manifest.PhaseByID(run.CurrentPhase)
	var ways []transitionWay
	if edgeID == "" && known && !current.Terminal {
		next, ok := manifest.ResolveAdvanceTargetForRun(run, run.CurrentPhase)
		if !ok {
			next = TransitionTargetComplete
		}
		_, declared := manifest.PhaseByID(next)
		if target == "" || target == next {
			ways = append(ways, transitionWay{target: next, completes: !ok, found: !ok || declared})
		}
	}
	if edgeID != "" || target != "" {
		for i := range current.Transitions {
			edge := &current.Transitions[i]
			if edgeID != "" && edge.ID != edgeID || target != "" && edge.To != target {
				continue
			}
			// An edge this actor can never take, nor ask a person to, is no
			// route to the target.
			if edgeID == "" && !edgeReachableBy(*edge, request.Actor) {
				continue
			}
			_, declared := manifest.PhaseByID(edge.To)
			ways = append(ways, transitionWay{target: edge.To, edge: edge, found: declared})
		}
	}
	if len(ways) == 0 {
		if target == "" {
			target = edgeID
		}
		return []transitionWay{{target: target}}
	}
	return ways
}

func edgeReachableBy(edge workflowdef.PhaseTransitionDef, actor string) bool {
	return workflowdef.TransitionActorAllowed(edge, actor) || workflowdef.TransitionActorAllowed(edge, workflowdef.TransitionActorHuman)
}

// checks verifies that the route exists and that the actor may take it.
func (w transitionWay) checks(run *api.WorkflowRun, request TransitionRequest) []TransitionCheck {
	if !w.found {
		return []TransitionCheck{unmetCheck(CheckTarget, ScopeHost, run.CurrentPhase, w.target, ReasonTargetNotFound, runstate.ErrTransitionUnknown)}
	}
	checks := []TransitionCheck{metCheck(CheckTarget, ScopeHost, run.CurrentPhase, w.target)}
	if w.edge == nil {
		return checks
	}
	switch {
	case workflowdef.TransitionActorAllowed(*w.edge, request.Actor):
		return append(checks, metCheck(CheckActor, ScopePhase, run.CurrentPhase, run.CurrentPhase))
	case workflowdef.TransitionActorAllowed(*w.edge, workflowdef.TransitionActorHuman):
		return append(checks, unmetCheck(CheckActor, ScopePhase, run.CurrentPhase, run.CurrentPhase, ReasonHumanApprovalPending, runstate.ErrTransitionActorDenied))
	default:
		return []TransitionCheck{unmetCheck(CheckTarget, ScopeHost, run.CurrentPhase, w.target, ReasonTargetNotFound, runstate.ErrTransitionActorDenied)}
	}
}

func scaffoldCheck(run *api.WorkflowRun, err error) TransitionCheck {
	if err == nil {
		return metCheck(CheckScaffold, ScopeHost, run.CurrentPhase, run.ID)
	}
	reason := ReasonEvaluationFailed
	if errors.Is(err, runstate.ErrScaffoldUnavailable) {
		reason = ReasonScaffoldUnavailable
	}
	return unmetCheck(CheckScaffold, ScopeHost, run.CurrentPhase, run.ID, reason, err)
}

func variablesDigest(vars map[string]any) (string, error) {
	raw, err := json.Marshal(vars)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
