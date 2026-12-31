package workerruntime

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/reenter"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// OnWorkflowPhaseEnter processes phase entry triggers, guidance, and topology hooks.
func (r *Runtime) OnWorkflowPhaseEnter(ctx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
	if rc == nil {
		return nil
	}
	var currentRun *wire.WorkflowRun
	if rc.EntryID > 0 && r.deps.Workflows != nil && r.deps.Workflows.Manager != nil && r.deps.Workflows.Manager.Store != nil {
		run, err := r.deps.Workflows.Manager.Store.Runs.Get(ctx, rc.RunID)
		if err != nil {
			return err
		}
		if run == nil || run.Status != wire.WorkflowRunStatusRunning || strings.TrimSpace(run.CurrentPhase) != strings.TrimSpace(rc.Phase) {
			return nil
		}
		vars, err := r.deps.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
		if err != nil {
			return err
		}
		if runstate.PhaseWakeFromVars(vars, run).EntryID != rc.EntryID {
			return nil
		}
		currentRun = run
	}
	r.deps.Sessions.Manager.Runner.Closeouts.BeginWorkflowPhase(ctx, rc.SessionID)
	// Bind progress before checklist writes on this phase.
	if r.deps.Progress != nil {
		if pStore := r.deps.Progress(); pStore != nil {
			if _, err := progress.AdoptActiveRun(ctx, pStore, rc.SessionID, rc.RunID); err != nil {
				return err
			}
		}
	}
	// Evaluate topology gates against the entering phase.
	if !rc.IsRunStart() && (strings.TrimSpace(def.BindTopologyStage) != "" || len(def.BindParallelGroup) > 0) {
		run := currentRun
		if run == nil {
			var err error
			run, err = r.deps.Workflows.Manager.Store.Runs.Get(ctx, rc.RunID)
			if err != nil {
				return err
			}
		}
		if run != nil && r.deps.StartOrchestratedTopology != nil {
			if rc.EntryID == 0 {
				run.CurrentPhase = rc.Phase
			}
			if err := r.deps.StartOrchestratedTopology(ctx, rc.SessionID, run); err != nil {
				return err
			}
		}
	}
	// Resolve phase-entry guidance through workflow bindings.
	env := anchor.Envelope{}
	if vars, err := r.deps.Workflows.Manager.Policy.ScaffoldVarsForSession(ctx, rc.SessionID); err == nil {
		if digest, ok := vars["evidence_digest"].(string); ok && strings.TrimSpace(digest) != "" {
			env.EvidenceDigest = strings.TrimSpace(digest)
		}
		if crit, ok := runstate.DotPathString(vars, "options.criterion"); ok {
			env.DesignForkCriterion = crit
		}
		if obligations := workflow.ObligationsFromVars(vars); obligations != nil {
			if env.Vars == nil {
				env.Vars = map[string]any{}
			}
			env.Vars["obligations"] = obligations
		}
		if spawnable, ok := runstate.ReviewIfSpawnableSnapshot(vars, rc.Phase); ok && len(spawnable) > 0 {
			if env.Vars == nil {
				env.Vars = map[string]any{}
			}
			env.Vars["spawnable_reviewers"] = spawnable
		}
		if verdicts, ok := vars["review_verdict"].(map[string]any); ok && len(verdicts) > 0 {
			if env.Vars == nil {
				env.Vars = map[string]any{}
			}
			env.Vars["review_verdict"] = verdicts
		}
		if manifest, err := r.deps.Workflows.Manager.Resolver.ForRunID(ctx, rc.RunID); err == nil {
			env.TopologyOutput = enteredTopologyOutput(manifest, rc.Phase, vars)
			if phase, ok := manifest.PhaseByID(rc.Phase); ok {
				if plan, found := runstate.FanoutPlanForPhase(vars, phase); found {
					env.FanoutPlanText = runstate.FormatFanoutPlan(plan)
				}
				env.MaxFanoutLegs = workflow.FanoutPlanMaxLegsForPhase(manifest, phase)
				if env.Vars == nil {
					env.Vars = map[string]any{}
				}
				if brief := manifest.ReportBrief(); brief != nil {
					env.Vars["rating_questions"] = brief.PromptText()
				}
				if rl := phase.ReviewLoop; rl != nil && len(rl.ClaimStatuses) > 0 {
					env.Vars["claim_statuses"] = rl.StatusWords()
					env.Vars["review_followup_attempts"] = rl.FollowupAttempts
				}
			}
		}
	}
	r.deps.Sessions.Manager.Coordinator.Guidance.EmitMatch(ctx, rc.SessionID, anchor.PhaseEntered, env, anchor.RunMatch(rc, "phase", rc.Phase))
	// Host-held phases park the coordinator.
	heldByHost := false
	if def.MayHostHold() {
		held, err := r.deps.Workflows.Manager.Obligations.HostObligationHeld(ctx, rc.SessionID)
		heldByHost = err == nil && held
	}
	if heldByHost {
		// Run start completes its topology hook before parking.
		if !rc.IsRunStart() {
			r.deps.Sessions.Manager.Runner.Execution.CancelForContinuation(rc.SessionID)
		}
		if r.deps.Coordinator != nil && r.deps.Coordinator() != nil {
			r.deps.Coordinator().CoordinatorLoop().Waits.ParkForHostObligation(ctx, rc.SessionID)
		}
	}
	if mode := workflowdef.ForceExecutionMode(def.OnEnter.SetExecutionMode); mode != "" {
		r.deps.Sessions.Manager.Coordinator.Runtime.PushModeTransitionCause(rc.SessionID, surface.ModeTransitionCause{
			Kind: surface.ModeTransitionCausePhaseHook,
			Mode: mode,
		})
	} else if manifest, err := r.deps.Workflows.Manager.Resolver.ForRunID(ctx, rc.RunID); err == nil {
		if vars, err := r.deps.Workflows.Manager.Policy.ScaffoldVarsForSession(ctx, rc.SessionID); err == nil {
			if mode, ok := workflowdef.WorkflowDefaultForceMode(manifest, vars); ok {
				r.deps.Sessions.Manager.Coordinator.Runtime.PushModeTransitionCause(rc.SessionID, surface.ModeTransitionCause{
					Kind: surface.ModeTransitionCauseWorkflowDefault,
					Mode: mode,
				})
			}
		}
	}
	return nil
}

// OnWorkflowPhaseReenter fires kicks configured on phase re-entry.
func (r *Runtime) OnWorkflowPhaseReenter(ctx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) {
	if rc == nil {
		return
	}
	kickID := strings.TrimSpace(def.OnReenter.InjectKick)
	if kickID == "" {
		return
	}
	id, ok := anchor.ParseID(kickID)
	if !ok {
		slog.WarnContext(ctx, "phase re-enter kick is not a catalog anchor", "session_id", rc.SessionID, "phase", def.ID, "kick", kickID)
		return
	}
	if id == anchor.WorkerTaskFinished || id == anchor.LegFinished {
		// The session's owed row shows the finished worker.
		return
	}
	env, err := r.deps.Sessions.Manager.Workers.Results.EnvelopeForTerminal(ctx, rc.SessionID, "")
	if err != nil {
		slog.WarnContext(ctx, "emit phase re-enter kick without its worker's facts", "session_id", rc.SessionID, "phase", def.ID, "error", err)
	}
	r.deps.Sessions.Manager.Coordinator.Guidance.Emit(ctx, rc.SessionID, id, env)
}

func (r *Runtime) parkWorkflowObligation(ctx context.Context, sessionID string, cancelTurn func()) (workflow.WakeOutcome, error) {
	held, err := r.deps.Workflows.Manager.Obligations.HostObligationHeld(ctx, sessionID)
	if err != nil {
		recordInactiveRun(ctx, sessionID, err)
		return workflow.WakeOutcomeError, err
	}
	if !held {
		return workflow.WakeOutcomeWoken, nil
	}
	if cancelTurn != nil {
		cancelTurn()
	}
	if r.deps.Coordinator != nil && r.deps.Coordinator() != nil {
		r.deps.Coordinator().CoordinatorLoop().Waits.ParkForHostObligation(ctx, sessionID)
	}
	actionoutcome.Register(ctx, sessionID).Resolve(actionoutcome.WakeResult(wire.WakeReasonHostObligationHeld))
	return workflow.WakeOutcomeHeld, nil
}

// OnWorkflowRunCompleted settles completed workflow runs.
func (r *Runtime) OnWorkflowRunCompleted(ctx context.Context, run *wire.WorkflowRun) {
	if run == nil || run.Status != wire.WorkflowRunStatusComplete {
		return
	}
	if err := r.deps.Sessions.Manager.Runner.Settlement.CompleteWorkflow(ctx, run.SessionID, run.ID); err != nil {
		slog.ErrorContext(ctx, "settle completed workflow", "session_id", run.SessionID, "run_id", run.ID, "error", err)
	}
}

func (r *Runtime) readActiveForEntry(ctx context.Context, run *wire.WorkflowRun, expectedEntryID int64) (*wire.WorkflowRun, map[string]any, runstate.PhaseWakeRecord, error) {
	if r.deps.Workflows.Manager.Vars != nil {
		unlock := r.deps.Workflows.Manager.Vars.Lock(run.ID)
		defer unlock()
	}
	active, err := r.deps.Workflows.Manager.Store.Runs.ActiveBySession(ctx, run.SessionID)
	if err != nil {
		return nil, nil, runstate.PhaseWakeRecord{}, err
	}
	if active == nil || active.ID != run.ID || active.Status != wire.WorkflowRunStatusRunning ||
		(strings.TrimSpace(run.CurrentPhase) != "" && strings.TrimSpace(active.CurrentPhase) != strings.TrimSpace(run.CurrentPhase)) {
		return nil, nil, runstate.PhaseWakeRecord{}, nil
	}
	vars, err := r.deps.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return nil, nil, runstate.PhaseWakeRecord{}, err
	}
	wake := runstate.PhaseWakeFromVars(vars, active)
	if expectedEntryID > 0 && wake.EntryID != expectedEntryID {
		return nil, nil, runstate.PhaseWakeRecord{}, nil
	}
	return active, vars, wake, nil
}

// EnsureWorkflowPhaseActive ensures a running workflow phase has its topology
// running and, when allowed, wakes the coordinator once.
func (r *Runtime) EnsureWorkflowPhaseActive(ctx context.Context, run *wire.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
	if run == nil {
		return workflow.WakeOutcomeHeld, nil
	}
	ctx = context.WithoutCancel(ctx)
	active, vars, wake, err := r.readActiveForEntry(ctx, run, req.EntryID)
	if err != nil {
		recordInactiveRun(ctx, run.SessionID, err)
		return workflow.WakeOutcomeError, err
	}
	if active == nil {
		recordInactiveRun(ctx, run.SessionID, nil)
		return workflow.WakeOutcomeHeld, nil
	}
	switch runstate.PhaseEntryStatus(vars) {
	case runstate.PhaseEntryAllowed:
	case runstate.PhaseEntryAwaitingRequest:
		return workflow.WakeOutcomeHeld, nil
	case runstate.PhaseEntryNeedsInitialActivation:
		if !req.ActivatingInitial {
			return workflow.WakeOutcomeHeld, nil
		}
	}
	manifest, err := r.deps.Workflows.Manager.Resolver.ForRunID(ctx, active.ID)
	if err != nil {
		recordInactiveRun(ctx, active.SessionID, err)
		return workflow.WakeOutcomeError, err
	}
	if req.NudgeCoordinator && wake.Kind == runstate.PhaseWakeReenter {
		if _, ok := workflowphases.ReenterLegForAdvance(manifest, wake.PreviousPhase, active.CurrentPhase, active.SessionID); ok {
			reenter.NudgeOnManifestReenter(ctx, r.deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges, active.SessionID, manifest, wake.PreviousPhase, active.CurrentPhase)
			return workflow.WakeOutcomeWoken, nil
		}
	}
	if r.deps.StartOrchestratedTopology != nil && (wake.PreviousPhase == "" || wake.Kind != runstate.PhaseWakeEntry || req.FromReconcile) {
		if err := r.deps.StartOrchestratedTopology(ctx, active.SessionID, active); err != nil {
			recordInactiveRun(ctx, active.SessionID, err)
			return workflow.WakeOutcomeError, err
		}
	}
	outcome, err := r.parkWorkflowObligation(ctx, active.SessionID, req.CancelPrecedingTurn)
	if err != nil || outcome == workflow.WakeOutcomeHeld {
		return outcome, err
	}
	if !req.NudgeCoordinator {
		return workflow.WakeOutcomeHeld, nil
	}
	switch wake.Kind {
	case runstate.PhaseWakeEntry:
		env := anchor.Envelope{}
		if def, ok := manifest.PhaseByID(active.CurrentPhase); ok && def.OnEnter.PromptCoordinator {
			env.PhaseEntryPrompt = &anchor.PhaseEntryPrompt{RunID: active.ID, PhaseID: active.CurrentPhase, EntryID: wake.EntryID}
		}
		r.deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges.WakeWorkflowPhase(ctx, active.SessionID, active.ID, wake.EntryID, env)
		return workflow.WakeOutcomeWoken, nil
	case runstate.PhaseWakeReenter, runstate.PhaseWakeResume:
		r.deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges.WakeWorkflowPhase(ctx, active.SessionID, active.ID, wake.EntryID, anchor.Envelope{})
		return workflow.WakeOutcomeWoken, nil
	}
	return workflow.WakeOutcomeHeld, nil
}

// OnWorkflowFeedbackPending emits a pending feedback kick.
func (r *Runtime) OnWorkflowFeedbackPending(ctx context.Context, sessionID, _ string) {
	r.deps.Sessions.Manager.Coordinator.Guidance.Emit(ctx, sessionID, anchor.FeedbackPending, anchor.Envelope{})
}

// OnWorkflowToolAskOpened parks coordinator for user input on tool ask.
func (r *Runtime) OnWorkflowToolAskOpened(ctx context.Context, sessionID, _ string) {
	if r.deps.Coordinator != nil && r.deps.Coordinator() != nil {
		r.deps.Coordinator().CoordinatorLoop().Waits.ParkForPendingUserInput(ctx, sessionID, "waiting for user ask")
	}
}

// OnWorkflowFeedbackResolved replaces pending guidance with the received feedback.
func (r *Runtime) OnWorkflowFeedbackResolved(ctx context.Context, sessionID, _, _, _ string) {
	r.deps.Sessions.Manager.Coordinator.Guidance.Drop(sessionID, anchor.FeedbackPending)
	r.deps.Sessions.Manager.Coordinator.Guidance.Emit(ctx, sessionID, anchor.FeedbackReceived, anchor.Envelope{})
}

// WakeWorkflowFeedback continues the coordinator after the feedback transition.
func (r *Runtime) WakeWorkflowFeedback(ctx context.Context, sessionID string) {
	r.deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges.ResumeWorkflow(ctx, sessionID, anchor.FeedbackReceived)
}

// OnWorkflowReviewLoopHeld emits loop decision kicks and nudges coordinator.
func (r *Runtime) OnWorkflowReviewLoopHeld(ctx context.Context, sessionID string, decisionRequired bool) {
	id := anchor.ReviewLoopContinue
	if decisionRequired {
		id = anchor.ReviewLoopDecide
	}
	r.deps.Sessions.Manager.Coordinator.Guidance.Emit(ctx, sessionID, id, anchor.Envelope{})
	_ = r.deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, sessionID, anchor.PhaseAdvanced, id, "", anchor.Envelope{})
}

// OnPlanCloseout advances the workflow run once its planned workers settle.
func (r *Runtime) OnPlanCloseout(ctx context.Context, sessionID, workflowRunID string) {
	if strings.TrimSpace(workflowRunID) == "" {
		return
	}
	advance := func(retryCtx context.Context) error {
		_, err := r.deps.Workflows.Manager.Phases.TryAutoAdvance(retryCtx, workflowRunID)
		if errors.Is(err, runstate.ErrNotFound) {
			return nil
		}
		return err
	}
	if r.deps.Retry != nil {
		r.deps.Retry(ctx, "plan_closeout_advance:"+workflowRunID, advance)
		return
	}
	if err := advance(ctx); err != nil {
		slog.WarnContext(ctx, "auto-advance workflow after plan closeout failed", "workflow_run_id", workflowRunID, "error", err)
	}
}

// NotifySettledPlanCloseout advances the active workflow run once every planned worker is settled.
func (r *Runtime) NotifySettledPlanCloseout(ctx context.Context, sessionID string) {
	runID, err := r.Plan.SettledWorkflowRunID(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "check plan closeout", "session_id", sessionID, "err", err)
		return
	}
	if runID != "" {
		r.OnPlanCloseout(ctx, sessionID, runID)
	}
}

// PlanCloseoutComplete reports whether the session's planned workers are
// settled. Workflow conditions are built before the plan service, so they
// hold this method rather than the service.
func (r *Runtime) PlanCloseoutComplete(ctx context.Context, sessionID string) (bool, error) {
	return r.Plan.CloseoutComplete(ctx, sessionID)
}

// PlanWorkIDs lists the session's started plan work, for the same reason.
func (r *Runtime) PlanWorkIDs(ctx context.Context, sessionID string) ([]string, error) {
	return r.Plan.SessionWorkIDs(ctx, sessionID)
}

// NotifyPromotedTask advances settled workflow runs when a worker overlay promotes.
func (r *Runtime) NotifyPromotedTask(ctx context.Context, task wire.WorkerTask) {
	r.NotifySettledPlanCloseout(ctx, task.ParentSessionID)
}

// OnScanCloseout retries planned-worker closeout after a terminal code scan.
func (r *Runtime) OnScanCloseout(ctx context.Context, completed wire.CodeScan) error {
	if completed.SessionID != "" {
		r.NotifySettledPlanCloseout(ctx, completed.SessionID)
	}
	return nil
}

// SessionVerdictCatalog is the session's effective submit_verdict schema, or
// the registered one when the session has no catalog view.
func (r *Runtime) SessionVerdictCatalog(ctx context.Context, sessionID string) map[string]any {
	if view := r.deps.Sessions.Manager.Catalog.ViewForSessionID(ctx, sessionID); view != nil && view.ToolSchemas != nil {
		if meta, ok := view.ToolSchemas.ToolMeta("submit_verdict"); ok {
			return meta.ArgsSchema
		}
	}
	if r.deps.Execution.Host != nil && r.deps.Execution.Host.Registry != nil {
		if meta, ok := r.deps.Execution.Host.Registry.Meta("submit_verdict"); ok {
			return meta.ArgsSchema
		}
	}
	return nil
}

// A missing check remains unknown. If evaluating other criteria fails,
// closeout retries the evaluation against the delivered result.
func (r *Runtime) roundCriteriaOutcomes(ctx context.Context, task *wire.WorkerTask, projectDir string, jobComplete bool, summary string, changes worker.RoundChanges, report *wire.WorkerChangeReport) string {
	outcomes, err := r.Plan.EvaluateRoundDelivery(ctx, workerplan.DeliveryInput{
		Job: task, ProjectDir: projectDir, JobComplete: jobComplete,
		Summary: summary, ModifiedPaths: changes.Paths, SurveyError: changes.Err,
		CheckError: changes.CheckErr, ChangeReport: report,
	})
	if err != nil {
		slog.WarnContext(ctx, "evaluate round criteria", "job_id", task.ID, "err", err)
		return ""
	}
	return workerrecords.EncodeCriteriaOutcomes(outcomes)
}

func recordInactiveRun(ctx context.Context, sessionID string, err error) {
	reason := wire.WakeReasonNoActiveRun
	if err != nil {
		reason = wire.WakeReasonLookupFailed
	}
	actionoutcome.Register(ctx, sessionID).Resolve(actionoutcome.WakeResult(reason))
}

// enteredTopologyOutput is the output of the topology stage bound by the phase
// that leads into entered, as the manifest declares it.
func enteredTopologyOutput(manifest workflowdef.Manifest, entered string, vars map[string]any) string {
	for _, def := range manifest.PhaseDefs {
		if def.Next != entered || def.BindTopologyStage == "" {
			continue
		}
		if text := runstate.TopologyStageOutput(vars, def.BindTopologyStage); text != "" {
			return text
		}
	}
	return ""
}
