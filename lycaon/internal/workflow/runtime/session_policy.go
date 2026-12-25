package runtime

import (
	"errors"
	workflowfacts "github.com/lycaon/lycaon/internal/session/workflowfacts"

	"context"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/spawn"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// runArchive names the sealed version a retired run reads its guidance from.
func runArchive(manifest workflowdef.Manifest) string {
	if !manifest.Retired {
		return ""
	}
	return extpacks.ArchiveKey(manifest.ID, manifest.Version)
}

// AgentToolAccess returns the active workflow's explicit breadth for an agent.
func (m *SessionPolicy) AgentToolAccess(ctx context.Context, sessionID, agentType string) (sandbox.ToolAccess, error) {
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		return sandbox.ToolAccessProfile, nil
	}
	active, manifest, err := m.activeManifest(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if active == nil || manifest.AgentToolAccess[agentType] != sandbox.ToolAccessAll {
		return sandbox.ToolAccessProfile, nil
	}
	return sandbox.ToolAccessAll, nil
}

// AssertSessionRunnable checks the workflow governing this session.
func (m *SessionPolicy) AssertSessionRunnable(ctx context.Context, sessionID string) error {
	if m == nil || sessionID == "" {
		return nil
	}
	mode, err := m.sessionMode(ctx, sessionID)
	if err != nil {
		return runstate.Unread("chat mode", err)
	}
	active, err := m.activeRunForPolicy(ctx, sessionID)
	if err != nil {
		return err
	}
	if active == nil {
		if mode == api.SessionModeAsk {
			return nil
		}
		sess, err := m.Sessions.Get(ctx, sessionID)
		if err != nil {
			return runstate.Unread("session of workflow", err)
		}
		if sess != nil && sess.IsWorkerChild() {
			return nil
		}
		return runstate.ErrNoActiveRun
	}
	return m.AssertRunnable(ctx, active.ID)
}

// AllowedAgents returns the workflow roster, including contributed agents for ambient runs.
func (m *SessionPolicy) AllowedAgents(ctx context.Context, sessionID string) ([]string, error) {
	active, manifest, err := m.activeManifest(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if active == nil {
		return spawn.AmbientAllowedAgents(), nil
	}
	if len(manifest.AllowedAgents) == 0 {
		return nil, nil
	}
	return m.RosterFor(active, manifest), nil
}

// RosterFor supplies the task roster shared by dispatch and prompt assembly.
func (m *SessionPolicy) RosterFor(active *api.WorkflowRun, manifest workflowdef.Manifest) []string {
	declared := append([]string(nil), manifest.AllowedAgents...)
	if !runstate.IsAmbientRun(active) {
		return declared
	}
	return spawn.WithContributedAgents(declared)
}

// CurrentPhase returns the active workflow phase for a session, or empty when none.
func (m *SessionPolicy) CurrentPhase(ctx context.Context, sessionID string) (string, error) {
	if m == nil || sessionID == "" {
		return "", nil
	}
	active, err := m.activeRunForPolicy(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if active == nil {
		return "", nil
	}
	return active.CurrentPhase, nil
}

// ActivePhaseHasReviewLoop reports whether the active phase declares a review_loop.
func (m *SessionPolicy) ActivePhaseHasReviewLoop(ctx context.Context, sessionID string) (bool, error) {
	_, _, phase, err := m.activePhase(ctx, sessionID)
	return phase.ReviewLoop != nil, err
}

// activeManifest returns the session's active run and its workflow, nil when no
// run is active.
func (m *SessionPolicy) activeManifest(ctx context.Context, sessionID string) (*api.WorkflowRun, workflowdef.Manifest, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, workflowdef.Manifest{}, nil
	}
	active, err := m.activeRunForPolicy(ctx, sessionID)
	if err != nil || active == nil {
		return nil, workflowdef.Manifest{}, err
	}
	manifest, err := m.Resolver.ForRun(ctx, active)
	if err != nil {
		return nil, workflowdef.Manifest{}, runstate.Unread("workflow of run", err)
	}
	return active, manifest, nil
}

// activePhase returns the session's active run, its workflow and the phase it is
// in. The run is nil and the phase empty when no run is active.
func (m *SessionPolicy) activePhase(ctx context.Context, sessionID string) (*api.WorkflowRun, workflowdef.Manifest, workflowdef.PhaseDef, error) {
	active, manifest, err := m.activeManifest(ctx, sessionID)
	if err != nil || active == nil {
		return nil, workflowdef.Manifest{}, workflowdef.PhaseDef{}, err
	}
	phase, err := manifest.CurrentPhase(active)
	if err != nil {
		return nil, workflowdef.Manifest{}, workflowdef.PhaseDef{}, err
	}
	return active, manifest, phase, nil
}

// ReportPhase reports whether the active run still has to reach its report phase.
func (m *SessionPolicy) ReportPhase(ctx context.Context, sessionID string) (workflowfacts.ReportPhase, error) {
	active, manifest, current, err := m.activePhase(ctx, sessionID)
	if err != nil || active == nil {
		return workflowfacts.ReportPhase{}, err
	}
	state := workflowfacts.ReportPhase{Phase: strings.TrimSpace(active.CurrentPhase)}
	for _, phase := range manifest.PhaseDefs {
		if workflowdef.PhaseHasGate(phase, "topology_report_delivered") {
			state.Declared = true
			state.Ahead = !workflowdef.PhaseHasGate(current, "topology_report_delivered")
			break
		}
	}
	return state, nil
}

// PendingObligations names the unsettled obligations of the active phase. One
// that could not be read is an error unless another is known to be unsettled.
func (m *SessionPolicy) PendingObligations(ctx context.Context, sessionID string) (workflowfacts.PendingObligations, error) {
	active, _, current, err := m.activePhase(ctx, sessionID)
	if err != nil || active == nil {
		return workflowfacts.PendingObligations{}, err
	}
	pending := workflowfacts.PendingObligations{Phase: strings.TrimSpace(active.CurrentPhase)}
	if !current.HasOnEnterObligations() {
		return pending, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return workflowfacts.PendingObligations{}, runstate.Unread("phase obligations", err)
	}
	sess, err := m.Sessions.Get(ctx, active.SessionID)
	if err != nil {
		return workflowfacts.PendingObligations{}, runstate.Unread("phase obligations", err)
	}
	// Check only obligation gates.
	ec := conditions.EvalContextFromRun(ctx, sess, active, vars)
	var unread error
	for _, ob := range current.OnEnter.Obligations {
		settled, err := m.Registry.Evaluate(workflowdef.ObligationGateLeaf(ob.Kind), ec)
		switch {
		case err != nil:
			unread = errors.Join(unread, err)
		case !settled:
			pending.Kinds = append(pending.Kinds, ob.Kind)
		}
	}
	if len(pending.Kinds) == 0 && unread != nil {
		return workflowfacts.PendingObligations{}, runstate.Unread("phase obligations", unread)
	}
	return pending, nil
}

// ActiveReviewVerdictPending reports an unsatisfied review-loop evidence gate.
func (m *SessionPolicy) ActiveReviewVerdictPending(ctx context.Context, sessionID string) (bool, error) {
	active, _, phase, err := m.activePhase(ctx, sessionID)
	if err != nil || active == nil || active.Status != api.WorkflowRunStatusRunning {
		return false, err
	}
	if phase.ReviewLoop == nil {
		return false, nil
	}
	key := strings.TrimSpace(phase.ReviewLoop.EvidenceKey)
	if key == "" {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return false, runstate.Unread("review verdict", err)
	}
	return !workflowgates.SatisfiedInVars(vars, "evidence_passed:"+key), nil
}

// ActiveManifest returns coordinator_profile and rules from the active workflow
// manifest, the zero value when no run is active.
func (m *SessionPolicy) ActiveManifest(ctx context.Context, sessionID string) (workflowfacts.ActiveWorkflowManifest, error) {
	active, manifest, phase, err := m.activePhase(ctx, sessionID)
	if err != nil || active == nil {
		return workflowfacts.ActiveWorkflowManifest{}, err
	}
	return workflowfacts.ActiveWorkflowManifest{
		CoordinatorProfile: strings.TrimSpace(manifest.CoordinatorProfile),
		Rules:              append([]string(nil), manifest.Rules...),
		HostPhaseAdvance:   workflowdef.EffectiveAdvancePolicy(manifest, phase) == api.AdvanceWhenGateMetAuto,
		Archive:            runArchive(manifest),
	}, nil
}

// ResolvedRequest returns the active run's resolved request. An unreadable run is an error,
// never a missing request.
func (m *SessionPolicy) ResolvedRequest(ctx context.Context, sessionID string) (workflowfacts.ResolvedWorkflowRequest, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return workflowfacts.ResolvedWorkflowRequest{}, nil
	}
	active, vars, err := m.Runs.ActiveStateBySession(ctx, sessionID)
	if err != nil {
		return workflowfacts.ResolvedWorkflowRequest{}, runstate.Unread("active workflow run", err)
	}
	if active == nil {
		return workflowfacts.ResolvedWorkflowRequest{}, nil
	}
	state, ok := runstate.RequestStateFromVars(vars)
	if !ok || state.Status != runstate.RequestStatusResolved {
		return workflowfacts.ResolvedWorkflowRequest{}, nil
	}
	opening, err := m.requestOpeningMessageID(ctx, active)
	if err != nil {
		return workflowfacts.ResolvedWorkflowRequest{}, err
	}
	return workflowfacts.ResolvedWorkflowRequest{RunID: active.ID, OpeningMessageID: opening, Text: strings.TrimSpace(state.Text)}, nil
}

// requestOpeningMessageID names where a run's request opened. An invoked child
// starts without its own start message: its request is the one an ancestor's
// start opened.
func (m *SessionPolicy) requestOpeningMessageID(ctx context.Context, run *api.WorkflowRun) (string, error) {
	for run.StartMessageID == "" && run.ParentRunID != nil {
		parent, err := m.Runs.Get(ctx, *run.ParentRunID)
		if err != nil {
			return "", runstate.Unread("parent workflow run "+*run.ParentRunID, err)
		}
		run = parent
	}
	return run.StartMessageID, nil
}

func (m *SessionPolicy) AssertRunnable(ctx context.Context, runID string) error {
	if runID == "" {
		return nil
	}
	run, err := m.Runs.Get(ctx, runID)
	if errors.Is(err, runstate.ErrNotFound) {
		return err
	}
	if err != nil {
		return runstate.Unread("workflow run", err)
	}
	switch run.Status {
	case api.WorkflowRunStatusRunning:
		if m != nil && m.Resolver != nil {
			manifest, err := m.Resolver.ForRun(ctx, run)
			if err == nil {
				_, err = manifest.CurrentPhase(run)
			}
			return runstate.Unread("workflow of run", err)
		}
		return nil
	case api.WorkflowRunStatusPaused:
		return &runstate.NotRunnableError{RunID: runID, Status: run.Status, Reason: "paused"}
	case api.WorkflowRunStatusPausedOnChild:
		return &runstate.NotRunnableError{RunID: runID, Status: run.Status, Reason: "paused_on_child"}
	case api.WorkflowRunStatusCanceled:
		return &runstate.NotRunnableError{RunID: runID, Status: run.Status, Reason: "canceled"}
	case api.WorkflowRunStatusComplete:
		return &runstate.NotRunnableError{RunID: runID, Status: run.Status, Reason: "complete"}
	default:
		return &runstate.NotRunnableError{RunID: runID, Status: run.Status, Reason: string(run.Status)}
	}
}

type PolicyBlueprints interface {
	PolicyContent(context.Context, string, string) (string, error)
}

type SessionPolicy struct {
	ResolveEffectiveMode func(context.Context, string) (store.RootAuthority, error)
	Blueprints           PolicyBlueprints
	Runs                 runstate.RunsRepository
	Resolver             *workflowcatalog.Resolver
	Sessions             Sessions
	Registry             *conditions.ConditionRegistry
	Gates                workflowgates.GateEvaluator
	Approvals            ApprovalState
}

func (m *SessionPolicy) gateEvaluator() workflowgates.GateEvaluator {
	if m != nil && m.Gates != nil {
		return m.Gates
	}
	return workflowgates.FailClosedGateEvaluator{}
}
func (m *SessionPolicy) HumanApprovalAwaiting(ctx context.Context, sessionID string) (bool, error) {
	if m == nil || m.Runs == nil {
		return false, nil
	}
	run, err := m.activeRunForPolicy(ctx, sessionID)
	if err != nil || run == nil {
		return false, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, runstate.Unread("approval of phase", err)
	}
	awaiting, err := m.Approvals.AwaitsHumanApproval(ctx, run, vars)
	return awaiting, runstate.Unread("approval of phase", err)
}
