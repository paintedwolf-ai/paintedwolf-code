package phases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	sessionposture "github.com/lycaon/lycaon/internal/session/posture"

	"github.com/lycaon/lycaon/internal/conditions"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Advance moves to the next manifest phase or completes the run for a person.
func (m *Service) Advance(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	unlockVars := m.Vars.LockOnce(runID)
	defer unlockVars()
	if replayed, ok, err := m.Journal.ReplayAndReconcile(ctx, runID, runstate.AdvanceCommandKind, struct{}{}, unlockVars); err != nil || ok {
		return replayed, err
	}
	exit, err := m.decideAdvance(ctx, runID, workflowdef.TransitionActorHuman)
	if err != nil {
		return nil, err
	}
	exit.release = unlockVars
	return exit.take(ctx)
}

// decideAdvance decides the default way out of the run's phase for actor. The
// caller has locked the run's variables.
func (m *Service) decideAdvance(ctx context.Context, runID, actor string) (*Exit, error) {
	ctx = runstate.WithCommand(ctx, runstate.AdvanceCommandKind, struct{}{})
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	evaluation := m.EvaluateTransition(ctx, run, TransitionRequest{
		ExpectedRevision: runstate.ExpectedRevision(ctx), Actor: actor, AskRound: inAskRound(ctx),
	})
	if !evaluation.Met() {
		return nil, m.refuseAdvance(ctx, run, evaluation)
	}
	exit, err := m.settleAdvance(ctx, run, evaluation, false, AdvanceOptions{})
	if err != nil {
		return nil, err
	}
	exit.convergeAfter(m, evaluation.manifest)
	return exit, nil
}

// refuseAdvance returns the error of the first check that stopped the advance.
// Unmet gates are also recorded on the run.
func (m *Service) refuseAdvance(ctx context.Context, run *api.WorkflowRun, evaluation TransitionEvaluation) error {
	check, _ := evaluation.Refusal()
	rejection := evaluation.gate
	if rejection == nil || !errors.Is(check.refusal, rejection) {
		return check.refusal
	}
	workflowStartLog.Info("phase gate blocked advance",
		"session_id", run.SessionID,
		"run_id", run.ID,
		"workflow_id", run.WorkflowID,
		"phase", run.CurrentPhase,
		"failed_gate", rejection.FailedGate,
		"failed_leaves", rejection.FailedLeaves,
		"blueprint_path", run.BlueprintPath,
	)
	vars := runstate.RecordGateFailure(evaluation.vars, rejection.FailedLeaves)
	return m.Journal.CommitRejected(ctx, run, runstate.AdvanceCommandKind, struct{}{}, vars, rejection)
}

// stampPhaseGatesOnLeave records satisfied gate leaves during departure.
func stampPhaseGatesOnLeave(vars map[string]any, def workflowdef.PhaseDef) map[string]any {
	for _, gate := range def.Gates {
		gate = strings.TrimSpace(gate)
		if gate == "" {
			continue
		}
		vars = runstate.SatisfyGateInVars(vars, gate)
	}
	return vars
}

// takeAdvance commits a met default transition and does what follows from it. It
// returns the run and the entry that its phase has afterwards.
func (m *Service) takeAdvance(ctx context.Context, run *api.WorkflowRun, evaluation TransitionEvaluation, auto bool, releaseVars func(), opts AdvanceOptions) (*api.WorkflowRun, int64, error) {
	before := *run
	priorEntryID := runstate.PhaseWakeFromVars(evaluation.vars, &before).EntryID
	exit, err := m.settleAdvance(ctx, run, evaluation, auto, opts)
	if err != nil {
		return &before, priorEntryID, err
	}
	exit.release = releaseVars
	if err := exit.Commit(ctx); err != nil {
		return &before, priorEntryID, err
	}
	exit.Release()
	after, entryID, err := exit.followUp(ctx)
	if err != nil {
		return &before, exit.entryID, err
	}
	return after, entryID, nil
}

// settleAdvance decides what a met default transition leaves: the run in the
// target phase, or completed.
func (m *Service) settleAdvance(ctx context.Context, run *api.WorkflowRun, evaluation TransitionEvaluation, auto bool, opts AdvanceOptions) (*Exit, error) {
	manifest, vars, next := evaluation.manifest, evaluation.vars, evaluation.way.target
	prevPhase := run.CurrentPhase
	command := runstate.CommandFromContext(ctx, "auto_advance", struct {
		Phase string `json:"phase"`
		Auto  bool   `json:"auto"`
	}{Phase: prevPhase, Auto: auto})
	vars = runstate.RecordGateFailure(vars, nil)
	projectDir := m.Resolver.ProjectDirForRun(ctx, run)
	previousDef, hasPreviousDef := manifest.PhaseForRun(run, prevPhase)
	if hasPreviousDef {
		// Persist gate satisfaction before leaving the phase.
		vars = stampPhaseGatesOnLeave(vars, previousDef)
	}
	// The mark is about the last step alone.
	vars = runstate.SeenHostAdvance(vars)
	if evaluation.way.target == "" {
		now := time.Now().UTC()
		run.Status = api.WorkflowRunStatusComplete
		run.CompletedAt = &now
	} else {
		run.CurrentPhase = next
		if auto && prevPhase != run.CurrentPhase {
			vars = stampHostAutoAdvancedFrom(vars, prevPhase)
		}
		var workerMutation runstate.WorkerMutation
		if def, ok := manifest.PhaseByID(next); ok {
			vars, workerMutation = prepareTopologyPhaseEntry(vars, def)
		}
		vars, err := ApplyPhaseOnEnter(ctx, PhaseEnterRequest{
			SessionID: run.SessionID, Manifest: manifest, PhaseID: next,
			Vars: vars, BlueprintPath: run.BlueprintPath,
			ReviewSpawnFilter: m.ReviewSpawnFilter,
		})
		if err != nil {
			return nil, err
		}
		if def, ok := manifest.PhaseByID(next); ok {
			vars, err = m.Approvals.AutoApproveOnPhase(ctx, run, manifest, def, vars)
			if err != nil {
				return nil, err
			}
		}
		now := time.Now().UTC()
		run.UpdatedAt = now
		terminalSink := false
		if def, found := manifest.PhaseByID(next); found {
			terminalSink = runstate.CompleteTerminalPhaseEntry(run, def, now)
		}
		var posture api.SessionPosture
		if def, found := manifest.PhaseByID(next); found && sessionposture.ValidSessionPosture(def.OnEnter.SetPosture) {
			posture = api.SessionPosture(def.OnEnter.SetPosture)
		}
		messages := make([]api.Message, 0, 2)
		if phaseID, feedback, pending := runstate.PendingPromptFromVars(vars); pending {
			var feedbackMessage *api.Message
			vars, feedbackMessage = runstate.BuildFeedbackAnnouncement(run, phaseID, feedback, vars,
				runstate.CommandMessageID(run, command.Kind, "feedback:"+phaseID))
			if feedbackMessage != nil {
				messages = append(messages, *feedbackMessage)
			}
		}
		var committedEntryID int64
		if terminalSink {
			boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
			run.EndMessageID = boundary.ID
			messages = append(messages, boundary)
		} else {
			wakeKind := runstate.PhaseWakeEntry
			if strings.TrimSpace(prevPhase) == strings.TrimSpace(next) && prevPhase != "" {
				wakeKind = runstate.PhaseWakeReenter
			}
			wakeOwed := true
			if def, found := manifest.PhaseByID(next); found && NeedsPhaseEnterChildInvoke(def, vars) {
				wakeOwed = false
			}
			committedEntryID = run.Revision + 1
			vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
				EntryID:       committedEntryID,
				Kind:          wakeKind,
				Phase:         next,
				PreviousPhase: prevPhase,
				WakeOwed:      wakeOwed,
			})
		}
		return m.newExit(ctx, run, prevPhase, command, vars, messages, posture, workerMutation, committedEntryID, func(ctx context.Context) (*api.WorkflowRun, int64, error) {
			if opts.OnCommittedAdvance != nil {
				opts.OnCommittedAdvance()
			}
			m.Feedback.NotifyPending(ctx, run.SessionID, vars)
			if runstate.RunHasBlueprint(run) {
				_ = m.Plans.SyncTranscriptForRun(ctx, run, false)
			}
			return m.finishPhaseEntry(ctx, run, manifest, projectDir, prevPhase, next, vars, terminalSink, auto, false, opts)
		})
	}
	run.UpdatedAt = time.Now().UTC()
	var messages []api.Message
	if run.Status == api.WorkflowRunStatusComplete {
		boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
		messages = append(messages, boundary)
		run.EndMessageID = boundary.ID
	}
	return m.newExit(ctx, run, prevPhase, command, vars, messages, "", runstate.WorkerMutation{}, 0, func(ctx context.Context) (*api.WorkflowRun, int64, error) {
		if opts.OnCommittedAdvance != nil {
			opts.OnCommittedAdvance()
		}
		if runstate.RunHasBlueprint(run) {
			_ = m.Plans.SyncTranscriptForRun(ctx, run, false)
		}
		if run.Status == api.WorkflowRunStatusComplete && !opts.InReconcile && m.Settlement != nil {
			if _, _, err := m.Settlement.ReconcileRunWithEntry(ctx, run.ID); err != nil {
				return nil, 0, err
			}
		}
		if auto {
			if prevPhase != run.CurrentPhase && !opts.SuppressWake {
				m.Publication.PublishPhaseAdvancedEvent(ctx, run, prevPhase)
			} else {
				m.Publication.PublishSession(ctx, run)
			}
		}
		return run, 0, nil
	})
}

// finishPhaseEntry runs post-commit phase entry hooks, phase-entry child
// reconciliation, publication, and terminal settlement in one shared order,
// returning the final run and the phase entry ID it ended in.
func (m *Service) finishPhaseEntry(
	ctx context.Context,
	run *api.WorkflowRun,
	manifest workflowdef.Manifest,
	projectDir, prevPhase, next string,
	vars map[string]any,
	terminalSink, auto, chosen bool,
	opts AdvanceOptions,
) (*api.WorkflowRun, int64, error) {
	var enterErr error
	entryID := runstate.PhaseWakeFromVars(vars, run).EntryID
	enteredDef, hasEnteredDef := manifest.PhaseByID(next)
	if hasEnteredDef && !terminalSink {
		if err := m.Entries.Trigger(ctx, run, entryID, projectDir, enteredDef); err != nil {
			enterErr = err
		}
		rc := &RunContext{
			SessionID:       run.SessionID,
			RunID:           run.ID,
			EntryID:         entryID,
			WorkflowID:      run.WorkflowID,
			WorkflowVersion: run.WorkflowVersion,
			Phase:           next,
			PreviousPhase:   prevPhase,
		}
		sameReenter := !chosen && strings.TrimSpace(prevPhase) == strings.TrimSpace(next) && prevPhase != ""
		if sameReenter {
			if m.PhaseReenterHook != nil {
				m.PhaseReenterHook(ctx, rc, enteredDef)
			}
		} else if m.PhaseEnterHook != nil {
			if err := m.PhaseEnterHook(ctx, rc, enteredDef); err != nil && enterErr == nil {
				enterErr = err
			}
		}
	}
	pendingChildInvoke := hasEnteredDef && !terminalSink && NeedsPhaseEnterChildInvoke(enteredDef, vars)
	if pendingChildInvoke && !opts.InReconcile && m.Settlement != nil {
		reconciled, recEntryID, err := m.Settlement.ReconcileRunWithEntry(ctx, run.ID)
		if err != nil && enterErr == nil {
			enterErr = err
		}
		if reconciled != nil {
			run = reconciled
			entryID = recEntryID
		}
	}
	if enterErr == nil && hasEnteredDef && !terminalSink && !pendingChildInvoke &&
		enteredDef.HasOnEnterObligations() && !run.Status.IsTerminal() {
		converged, convergedEntryID, err := m.convergeEnteredPhases(ctx, run, manifest, opts)
		if err != nil {
			enterErr = err
		} else if converged != nil && (converged.CurrentPhase != run.CurrentPhase || converged.Status != run.Status || converged.Revision != run.Revision) {
			if convergedEntryID > 0 {
				entryID = convergedEntryID
			}
			return converged, entryID, nil
		}
	}
	if chosen || prevPhase != run.CurrentPhase {
		if opts.SuppressWake || (pendingChildInvoke && opts.InReconcile) {
			// Initial activation or ReconcileRun child invocation handles any
			// wake; publish session state without firing a premature wake.
			m.Publication.PublishSession(ctx, run)
		} else {
			// Publish every committed phase transition and wake through the shared wake place.
			if m.Settlement != nil {
				if err := m.Settlement.WakePhase(ctx, run, entryID); err != nil && enterErr == nil {
					enterErr = err
				}
			}
			m.Publication.PublishPhaseAdvancedEvent(ctx, run, prevPhase)
		}
	} else {
		m.Publication.PublishSession(ctx, run)
		if auto && !opts.SuppressWake {
			if err := m.invokePhaseAutoAdvancedIfConfigured(ctx, manifest, run, prevPhase, entryID); err != nil && enterErr == nil {
				enterErr = err
			}
		}
	}
	if enterErr != nil {
		return nil, 0, enterErr
	}
	if terminalSink && !opts.InReconcile && m.Settlement != nil {
		reconciled, recEntryID, err := m.Settlement.ReconcileRunWithEntry(ctx, run.ID)
		if err != nil {
			return nil, 0, err
		}
		if reconciled != nil {
			return reconciled, recEntryID, nil
		}
	}
	return run, entryID, nil
}

// invokePhaseAutoAdvancedIfConfigured reports a configured same-phase re-entry.
func (m *Service) invokePhaseAutoAdvancedIfConfigured(ctx context.Context, manifest workflowdef.Manifest, run *api.WorkflowRun, previousPhase string, entryID int64) error {
	if m == nil || run == nil || m.Settlement == nil {
		return nil
	}
	if _, ok := ReenterLegForAdvance(manifest, previousPhase, run.CurrentPhase, run.SessionID); !ok {
		return nil
	}
	return m.Settlement.WakePhase(ctx, run, entryID)
}

// TryAutoAdvanceThroughCommittedGates advances across satisfied phases up to maxHops.
func (m *Service) TryAutoAdvanceThroughCommittedGates(ctx context.Context, runID string, maxHops int) (*api.WorkflowRun, error) {
	if m == nil {
		return nil, nil
	}
	if maxHops <= 0 {
		maxHops = 1
	}
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	for i := 0; i < maxHops; i++ {
		prev := run.CurrentPhase
		nextRun, _, err := m.tryAutoAdvanceOne(ctx, run.ID, AdvanceOptions{})
		if err != nil {
			return run, err
		}
		run = nextRun
		if run.CurrentPhase == prev {
			break
		}
	}
	return run, nil
}

// ConvergeEnteredPhases advances through already-settled obligation phases and
// returns the committed phase entry ID when an advance occurred.
func (m *Service) ConvergeEnteredPhases(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, opts AdvanceOptions) (*api.WorkflowRun, int64, error) {
	return m.convergeEnteredPhases(ctx, run, manifest, opts)
}

// convergeEnteredPhases advances through already-settled obligation phases.
func (m *Service) convergeEnteredPhases(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, opts AdvanceOptions) (*api.WorkflowRun, int64, error) {
	if m == nil || run == nil || run.Status.IsTerminal() {
		return run, 0, nil
	}
	var lastEntryID int64
	for range manifest.Phases {
		def, err := manifest.CurrentPhase(run)
		if err != nil {
			return nil, lastEntryID, err
		}
		if !def.HasOnEnterObligations() {
			return run, lastEntryID, nil
		}
		previousPhase := run.CurrentPhase
		nextRun, nextEntryID, err := m.tryAutoAdvanceOne(ctx, run.ID, opts)
		if nextEntryID > 0 {
			lastEntryID = nextEntryID
		}
		if err != nil {
			if nextRun != nil {
				return nextRun, lastEntryID, err
			}
			return run, lastEntryID, err
		}
		run = nextRun
		if run.CurrentPhase == previousPhase || run.Status.IsTerminal() {
			return run, lastEntryID, nil
		}
	}
	return run, lastEntryID, nil
}

// TryAutoAdvance commits Advance when all complete_when leaves for the current phase are satisfied.
func (m *Service) TryAutoAdvance(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	run, _, err := m.TryAutoAdvanceWithOptions(ctx, runID, AdvanceOptions{})
	return run, err
}

// TryAutoAdvanceWithEntry commits Advance when all complete_when leaves for the
// current phase are satisfied and returns the run's committed phase entry ID.
func (m *Service) TryAutoAdvanceWithEntry(ctx context.Context, runID string) (*api.WorkflowRun, int64, error) {
	return m.TryAutoAdvanceWithOptions(ctx, runID, AdvanceOptions{})
}

// TryAutoAdvanceWithOptions commits Advance with explicit single-call options
// and returns the committed phase entry ID when an advance occurred.
func (m *Service) TryAutoAdvanceWithOptions(ctx context.Context, runID string, opts AdvanceOptions) (*api.WorkflowRun, int64, error) {
	run, entryID, err := m.tryAutoAdvanceOne(ctx, runID, opts)
	if err != nil || run == nil || run.Status.IsTerminal() {
		return run, entryID, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return run, entryID, err
	}
	converged, convEntryID, err := m.convergeEnteredPhases(ctx, run, manifest, opts)
	if convEntryID > 0 {
		entryID = convEntryID
	}
	return converged, entryID, err
}

func boundTopologyStagesComplete(def workflowdef.PhaseDef, vars map[string]any) bool {
	bound := def.BoundStages()
	if len(bound) == 0 {
		return false
	}
	for _, stage := range bound {
		if !runstate.TopologyStageComplete(vars, stage) {
			return false
		}
	}
	return true
}

// NeedsPhaseEnterChildInvoke reports whether a running phase still owes its
// phase-entry child workflow start.
func NeedsPhaseEnterChildInvoke(def workflowdef.PhaseDef, vars map[string]any) bool {
	if def.InvokeWorkflow == nil {
		return false
	}
	trigger := def.InvokeTrigger
	if trigger == "" {
		trigger = workflowdef.InvokeTriggerPhaseEnter
	}
	if trigger != workflowdef.InvokeTriggerPhaseEnter {
		return false
	}
	if id, _ := runstate.DotPathString(vars, "child_run.id"); strings.TrimSpace(id) != "" {
		return false
	}
	status, _ := runstate.DotPathString(vars, "child_run.status")
	return strings.TrimSpace(status) == ""
}

func (m *Service) tryAutoAdvanceOne(ctx context.Context, runID string, opts AdvanceOptions) (*api.WorkflowRun, int64, error) {
	unlockVars := m.Vars.LockOnce(runID)
	defer unlockVars()
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, 0, err
	}
	if run.Status != api.WorkflowRunStatusRunning {
		return run, 0, nil
	}
	evaluation := m.EvaluateTransition(ctx, run, TransitionRequest{Actor: TransitionActorHost, AskRound: inAskRound(ctx), Automatic: true})
	switch runstate.PhaseEntryStatus(evaluation.vars) {
	case runstate.PhaseEntryAllowed:
	case runstate.PhaseEntryAwaitingRequest:
		return run, 0, nil
	case runstate.PhaseEntryNeedsInitialActivation:
		if !opts.ActivatingInitial {
			return run, 0, nil
		}
	}
	currentEntryID := runstate.PhaseWakeFromVars(evaluation.vars, run).EntryID
	check, refused := evaluation.Refusal()
	if refused && check.Kind != CheckEntry {
		if check.Reason == ReasonGateUnmet && !opts.InReconcile && m.Settlement != nil {
			if def, ok := evaluation.manifest.PhaseForRun(run, run.CurrentPhase); ok &&
				NeedsPhaseEnterChildInvoke(def, evaluation.vars) {
				unlockVars()
				reconciled, recEntryID, recErr := m.Settlement.ReconcileRunWithEntry(ctx, run.ID)
				return reconciled, recEntryID, recErr
			}
		}
		held, holdErr := m.holdAutoAdvance(ctx, run, check)
		return held, currentEntryID, holdErr
	}
	if def, ok := evaluation.manifest.PhaseForRun(run, run.CurrentPhase); ok {
		if workflowdef.EffectiveAdvancePolicy(evaluation.manifest, def) == api.AdvanceWhenGateMetCoordinator {
			if !conditions.DotPathTruthy(evaluation.vars, "phase_skipped."+run.CurrentPhase) &&
				!boundTopologyStagesComplete(def, evaluation.vars) {
				return run, currentEntryID, nil
			}
		}
	}
	if refused {
		held, holdErr := m.holdAutoAdvance(ctx, run, check)
		return held, currentEntryID, holdErr
	}
	return m.takeAdvance(ctx, run, evaluation, true, unlockVars, opts)
}

// holdAutoAdvance leaves the run where it is. Unsettled work is not an error;
// a transition that could not be evaluated is.
func (m *Service) holdAutoAdvance(ctx context.Context, run *api.WorkflowRun, check TransitionCheck) (*api.WorkflowRun, error) {
	if !check.Reason.IsEvaluationError() {
		return run, nil
	}
	if check.Reason == ReasonEvaluationFailed && check.Kind.IsPhaseGate() {
		slog.WarnContext(ctx, "phase gate evaluation failed; auto-advance held",
			"run_id", run.ID, "phase", run.CurrentPhase, "err", check.refusal)
		return run, fmt.Errorf("evaluate phase gate for run %s phase %s: %w", run.ID, run.CurrentPhase, check.refusal)
	}
	return run, check.refusal
}
