package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// PauseReasonRecoveryHeld is stored on pause_reason when startup recovery
// pauses a single run so other runs and app startup continue.
const PauseReasonRecoveryHeld = "recovery_held"

// ErrSubworkflowDepthExceeded is returned when a child run attempts to invoke another workflow.
var ErrSubworkflowDepthExceeded = errors.New("subworkflow depth exceeded (max 1)")

// ErrChildRunActive is returned when a parent already has a non-terminal child run.
var ErrChildRunActive = errors.New("child workflow run already active")

// WakeOutcome classifies the result of attempting to ensure phase work and wake a run.
type WakeOutcome int

const (
	// WakeOutcomeWoken means the coordinator was woken for this phase.
	WakeOutcomeWoken WakeOutcome = iota
	// WakeOutcomeHeld means the wake was intentionally withheld for a known reason
	// (host obligation, inactive run, open start request, or nudge disabled).
	WakeOutcomeHeld
	// WakeOutcomeError means required host state could not be read or started.
	WakeOutcomeError
)

// PhaseWorkRequest describes a single-call request to ensure phase work and
// optionally wake the coordinator for a committed phase entry.
type PhaseWorkRequest struct {
	EntryID             int64
	NudgeCoordinator    bool
	ActivatingInitial   bool
	FromReconcile       bool
	CancelPrecedingTurn func()
}

// RequestPhaseRecovery resumes a resolved start request whose initial phase was
// not yet activated.
type RequestPhaseRecovery interface {
	ResumeResolvedRequestPhase(context.Context, *api.WorkflowRun) (bool, error)
}

// Children starts child runs and settles their parents.
type Children struct {
	Runs              runstate.RunsRepository
	Starts            runstate.StartsRepository
	Sessions          SessionReader
	Resolver          *catalog.Resolver
	Vars              *runstate.Variables
	Journal           *runstate.Journal
	Blueprints        *workflowblueprints.Service
	Approvals         *Approvals
	Phases            *workflowphases.Service
	Entries           *workflowphases.Entries
	Publication       *publication.Runs
	Cleanup           *workflowlifecycle.Cleanup
	Requests          RequestPhaseRecovery
	ReviewSpawnFilter func(context.Context, string, string, []string) []string
	OnRunCompleted    func(context.Context, *api.WorkflowRun)
	EnsurePhaseWork    func(ctx context.Context, run *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error)
	HostTurnBlocked    func(ctx context.Context, sessionID string) (bool, error)
	HostObligationHeld func(ctx context.Context, sessionID string) (bool, error)
	ScreenRequest      func(context.Context, string, string) string
	woken              runEntryGate
}

const maxReconcileSteps = 16

type runEntryGate struct {
	mu    sync.Mutex
	entry map[string]int64
}

func (g *runEntryGate) claim(runID string, entryID int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entry == nil {
		g.entry = make(map[string]int64)
	}
	if prev, ok := g.entry[runID]; ok && entryID <= prev {
		return false
	}
	g.entry[runID] = entryID
	return true
}

func (g *runEntryGate) unclaim(runID string, entryID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entry != nil && g.entry[runID] == entryID {
		g.entry[runID] = entryID - 1
	}
}

func (g *runEntryGate) forget(runID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entry, runID)
}

type reconcileOptions struct {
	wakeUnchanged       bool
	suppressWake        bool
	activatingInitial   bool
	enteredPhaseOnly    bool
	announcedChildID    string
	onCommittedAdvance  func()
	cancelPrecedingTurn func()
}

type reconcileRunError struct {
	runID string
	err   error
}

func (e *reconcileRunError) Error() string { return e.err.Error() }
func (e *reconcileRunError) Unwrap() error { return e.err }

func wrapReconcileRunError(runID string, err error) error {
	if err == nil {
		return nil
	}
	var existing *reconcileRunError
	if errors.As(err, &existing) {
		return err
	}
	return &reconcileRunError{runID: runID, err: err}
}

// InvokeChild starts a child workflow run for parentRunID and pauses the parent
// on its current phase.
func (m *Children) InvokeChild(ctx context.Context, parentRunID string, spec workflowdef.InvokeWorkflowSpec) (*api.WorkflowRun, error) {
	return m.invokeChild(ctx, parentRunID, spec, nil, false)
}

func (m *Children) readParentForChildStart(ctx context.Context, parentRunID string) (*api.WorkflowRun, map[string]any, error) {
	unlockVars := m.Vars.Lock(parentRunID)
	defer unlockVars()
	parent, err := m.Runs.Get(ctx, parentRunID)
	if err != nil {
		return nil, nil, err
	}
	parentVars, err := m.Runs.GetScaffoldVars(ctx, parent.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("read parent workflow vars: %w", err)
	}
	return parent, parentVars, nil
}

func phaseEntryPermitted(vars map[string]any, activatingInitial bool) bool {
	switch runstate.PhaseEntryStatus(vars) {
	case runstate.PhaseEntryAllowed:
		return true
	case runstate.PhaseEntryNeedsInitialActivation:
		return activatingInitial
	default:
		return false
	}
}

func phaseEnterInvokePending(parent *api.WorkflowRun, def workflowdef.PhaseDef, vars map[string]any, activatingInitial bool) bool {
	return parent != nil &&
		parent.Status == api.WorkflowRunStatusRunning &&
		parent.CurrentPhase == def.ID &&
		phaseEntryPermitted(vars, activatingInitial) &&
		workflowphases.NeedsPhaseEnterChildInvoke(def, vars)
}

func (m *Children) invokeChild(
	ctx context.Context,
	parentRunID string,
	spec workflowdef.InvokeWorkflowSpec,
	phaseEnterDef *workflowdef.PhaseDef,
	activatingInitial bool,
) (*api.WorkflowRun, error) {
	if m == nil || m.Runs == nil {
		return nil, fmt.Errorf("workflow manager required")
	}
	parent, parentVars, err := m.readParentForChildStart(ctx, parentRunID)
	if err != nil {
		return nil, err
	}
	if phaseEnterDef != nil && !phaseEnterInvokePending(parent, *phaseEnterDef, parentVars, activatingInitial) {
		return nil, nil
	}
	if !phaseEntryPermitted(parentVars, activatingInitial) {
		return nil, nil
	}
	if parent.ParentRunID != nil && strings.TrimSpace(*parent.ParentRunID) != "" {
		return nil, ErrSubworkflowDepthExceeded
	}
	workflowID := strings.TrimSpace(spec.WorkflowID)
	version := strings.TrimSpace(spec.Version)
	if workflowID == "" || version == "" {
		return nil, fmt.Errorf("invoke_workflow workflow_id and version required")
	}
	child, err := m.Runs.LatestChildByParentRunID(ctx, parent.ID)
	if err != nil {
		return nil, err
	}
	if child != nil && !child.Status.IsTerminal() {
		if child.WorkflowID == workflowID && child.WorkflowVersion == version {
			return child, nil
		}
		return nil, ErrChildRunActive
	}
	if parent.Status != api.WorkflowRunStatusRunning {
		return nil, &runstate.NotRunnableError{RunID: parent.ID, Status: parent.Status, Reason: "parent not running"}
	}
	sess, err := m.Sessions.Get(ctx, parent.SessionID)
	if err != nil {
		return nil, err
	}
	childManifest, err := m.Resolver.ForSession(ctx, sess.WorkspacePath, parent.SessionID, workflowID, version)
	if err != nil {
		return nil, err
	}
	if err := workflowdef.ManifestAllowsAsChild(childManifest); err != nil {
		return nil, err
	}
	blueprintPath, err := m.resolveChildBlueprint(ctx, parent, childManifest, spec.Blueprint, sess.WorkspacePath)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	parentID := parent.ID
	childRun := &api.WorkflowRun{
		ID:              uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("workflow-child:%s:%d:%s@%s", parent.ID, parent.Revision, childManifest.ID, childManifest.Version))).String(),
		SessionID:       parent.SessionID,
		ProjectID:       parent.ProjectID,
		ParentRunID:     &parentID,
		WorkflowID:      childManifest.ID,
		WorkflowVersion: childManifest.Version,
		AttachPolicy:    string(childManifest.Attach.Policy),
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    childManifest.FirstPhase(),
		BlueprintPath:   blueprintPath,
	}
	vars, err := workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
		SessionID: parent.SessionID, Manifest: childManifest,
		PhaseID: childRun.CurrentPhase, BlueprintPath: childRun.BlueprintPath,
		ReviewSpawnFilter: m.ReviewSpawnFilter,
	})
	if err != nil {
		return nil, err
	}
	if childManifest.Controls.ContentReview != nil {
		vars = runstate.ApplyPhaseContentReviewVars(vars, workflowdef.PhaseDef{ContentReview: childManifest.Controls.ContentReview})
	}
	if childManifest.Request != nil {
		vars = m.initChildRequestVars(ctx, parent, parentVars, childManifest.Request, vars)
	}
	vars = runstate.SaveBaselinePosture(vars, sess.Posture)
	terminalSink := false
	if def, ok := childManifest.PhaseByID(childRun.CurrentPhase); ok {
		terminalSink = runstate.CompleteTerminalPhaseEntry(childRun, def, now)
		if terminalSink {
			childRun.UpdatedAt = now
		}
	}
	projectDir := sess.WorkspacePath
	parent.Status = api.WorkflowRunStatusPausedOnChild
	parent.UpdatedAt = now
	boundary := runstate.NewCommandBoundary(parent, parent.Revision, "paused_on_child", parent.CurrentPhase, "")
	messages := []api.Message{boundary}
	if terminalSink {
		childBoundary := runstate.NewCommandBoundary(childRun, childRun.Revision, "completed", childRun.CurrentPhase, "")
		childRun.EndMessageID = childBoundary.ID
		messages = append(messages, childBoundary)
	}
	snapshot, err := workflowdef.EncodeRunManifest(childManifest)
	if err != nil {
		return nil, err
	}
	if !terminalSink && runstate.PhaseEntryAllowedForVars(vars) {
		wakeOwed := true
		if def, ok := childManifest.PhaseByID(childRun.CurrentPhase); ok && workflowphases.NeedsPhaseEnterChildInvoke(def, vars) {
			wakeOwed = false
		}
		vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
			EntryID:  1,
			Kind:     runstate.PhaseWakeEntry,
			Phase:    childRun.CurrentPhase,
			WakeOwed: wakeOwed,
		})
	}
	parentVars = SetChildRunIDVar(parentVars, childRun.ID)
	mutation := runstate.ChildStartMutation{ManifestYAML: snapshot, ProjectDir: projectDir, Vars: vars, ParentVars: parentVars, Messages: messages,
		Posture: runstate.MutationPosture(childRun, vars, workflowdef.StartPosture(childManifest, childRun.CurrentPhase))}
	if err := m.Starts.StartChild(ctx, parent, childRun, mutation); err != nil {
		if phaseEnterDef != nil && errors.Is(err, runstate.ErrRevisionConflict) {
			current, currentVars, readErr := m.readParentForChildStart(ctx, parentRunID)
			if readErr == nil && !phaseEnterInvokePending(current, *phaseEnterDef, currentVars, activatingInitial) {
				return nil, nil
			}
		}
		return nil, err
	}
	return m.finishChildStart(ctx, sess, parent, childRun, childManifest, vars, projectDir, terminalSink, phaseEnterDef)
}

func (m *Children) finishChildStart(
	ctx context.Context,
	sess *api.Session,
	parent, childRun *api.WorkflowRun,
	childManifest workflowdef.Manifest,
	vars map[string]any,
	projectDir string,
	terminalSink bool,
	phaseEnterDef *workflowdef.PhaseDef,
) (*api.WorkflowRun, error) {
	var enterErr error
	if def, ok := childManifest.PhaseByID(childRun.CurrentPhase); ok && !terminalSink {
		childEntryID := runstate.PhaseWakeFromVars(vars, childRun).EntryID
		if childEntryID <= 0 {
			childEntryID = 1
		}
		if err := m.Entries.Trigger(ctx, childRun, childEntryID, projectDir, def); err != nil {
			enterErr = err
		}
		if m.Phases.PhaseEnterHook != nil {
			if err := m.Phases.PhaseEnterHook(ctx, &workflowphases.RunContext{
				SessionID:       childRun.SessionID,
				RunID:           childRun.ID,
				EntryID:         childEntryID,
				WorkflowID:      childRun.WorkflowID,
				WorkflowVersion: childRun.WorkflowVersion,
				Phase:           childRun.CurrentPhase,
			}, def); err != nil && enterErr == nil {
				enterErr = err
			}
		}
	}
	m.Publication.Publish(ctx, sess, childRun)
	if terminalSink {
		if phaseEnterDef == nil {
			if _, err := m.ReconcileRun(ctx, childRun.ID); err != nil {
				return nil, err
			}
		}
		return childRun, nil
	}
	m.Publication.PublishSession(ctx, parent)
	if enterErr != nil {
		return nil, enterErr
	}
	if phaseEnterDef == nil {
		if _, err := m.ReconcileRun(ctx, childRun.ID); err != nil {
			return nil, err
		}
	}
	return childRun, nil
}

func (m *Children) resolveChildBlueprint(
	ctx context.Context,
	parent *api.WorkflowRun,
	child workflowdef.Manifest,
	mode workflowdef.ChildBlueprintMode,
	projectDir string,
) (string, error) {
	switch mode {
	case workflowdef.ChildBlueprintNone:
		return "", nil
	case workflowdef.ChildBlueprintOwn:
		if m.Blueprints.Creator == nil {
			return "", runstate.ErrPlanDraftRequired
		}
		fixedPath := ""
		if child.Blueprint != nil {
			fixedPath = strings.TrimSpace(child.Blueprint.Path)
		}
		return m.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{}, parent.ProjectID, fixedPath, child.ID, parent.SessionID, "")
	case workflowdef.ChildBlueprintInherit:
		path := strings.TrimSpace(parent.BlueprintPath)
		if path == "" {
			return "", runstate.ErrInheritedBlueprintNotApproved
		}
		approved, err := m.Approvals.InheritedMatches(ctx, parent, projectDir, path)
		if err != nil {
			return "", err
		}
		if !approved {
			return "", runstate.ErrInheritedBlueprintNotApproved
		}
		return path, nil
	default:
		return "", fmt.Errorf("invoke_workflow.blueprint required")
	}
}

// ReconcileRun reads the stored state of runID under its lock and performs
// any missing follow-up work under the host context: settling a terminal
// child the run waits for, starting a pending phase-entry child, advancing
// through satisfied gates, and ensuring the active phase has work running.
func (m *Children) ReconcileRun(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	return m.reconcileRun(ctx, runID, reconcileOptions{wakeUnchanged: true})
}

// ReconcileRunWithAdvanceHook reconciles runID and invokes onCommittedAdvance
// only if reconciliation commits a phase advancement, strictly before
// post-commit phase entry or successor dispatch runs.
func (m *Children) ReconcileRunWithAdvanceHook(ctx context.Context, runID string, onCommittedAdvance func()) (*api.WorkflowRun, error) {
	return m.reconcileRun(ctx, runID, reconcileOptions{wakeUnchanged: true, onCommittedAdvance: onCommittedAdvance})
}

// ReconcileCommandReplay catches up follow-up work for a replayed command.
// Phase-entry commands (advance, transition) converge entered obligation phases
// without auto-advancing non-obligation phases beyond what the initial command did.
func (m *Children) ReconcileCommandReplay(ctx context.Context, runID, kind string) (*api.WorkflowRun, error) {
	enteredOnly := kind == runstate.AdvanceCommandKind || kind == runstate.FireTransitionCommandKind
	return m.reconcileRun(ctx, runID, reconcileOptions{wakeUnchanged: true, enteredPhaseOnly: enteredOnly})
}

// ReconcileInitial converges a newly started run without emitting coordinator
// wakes; ActivateInitial emits the single initial wake when requested.
func (m *Children) ReconcileInitial(ctx context.Context, runID string, cancelPreceding func()) (*api.WorkflowRun, int64, error) {
	return m.reconcileRunWithEntry(ctx, runID, reconcileOptions{
		wakeUnchanged:       false,
		suppressWake:        true,
		activatingInitial:   true,
		cancelPrecedingTurn: cancelPreceding,
	})
}

// AcknowledgePhaseEntry clears WakeOwed when runID is still on the matching
// committed (entryID, phase). A stale acknowledgement cannot clear newer work.
func (m *Children) AcknowledgePhaseEntry(ctx context.Context, runID string, entryID int64, phase string) error {
	if m == nil || m.Vars == nil || strings.TrimSpace(runID) == "" || entryID <= 0 {
		return nil
	}
	_, _, err := m.Vars.StampForPhaseEntry(ctx, runID, entryID, phase, func(_ context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		updated, changed := runstate.ClearPhaseWakeOwed(vars, current, entryID, phase)
		return updated, changed, nil
	})
	return err
}

type entryDeliveryDecision struct {
	wakeOwed bool
	hostHeld bool
}

// entryDelivery is the single common decision for whether run's committed
// phase entry still owes coordinator delivery (and is not turn-blocked) or is
// held by an open host obligation. Both reconcileRunning and transcript orphan
// recovery consult this decision.
func (m *Children) entryDelivery(ctx context.Context, run *api.WorkflowRun, vars map[string]any, allowLegacyWake bool) (entryDeliveryDecision, error) {
	if m == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return entryDeliveryDecision{}, nil
	}
	var dec entryDeliveryDecision
	if wake, hasCommitted := runstate.CommittedPhaseWakeFromVars(vars, run); hasCommitted {
		if wake.WakeOwed {
			blocked := false
			if m.HostTurnBlocked != nil {
				var err error
				if blocked, err = m.HostTurnBlocked(ctx, run.SessionID); err != nil {
					return entryDeliveryDecision{}, err
				}
			}
			dec.wakeOwed = !blocked
		}
	} else if !runstate.HasPhaseWakeVar(vars) && allowLegacyWake {
		// Genuine legacy rows predating phase_wake preserve caller wake intent.
		dec.wakeOwed = true
	}
	if m.HostObligationHeld != nil {
		held, err := m.HostObligationHeld(ctx, run.SessionID)
		if err != nil {
			return entryDeliveryDecision{}, err
		}
		dec.hostHeld = held
	}
	return dec, nil
}

// EntryOwesWork reports whether run's committed phase entry still owes
// coordinator delivery or is held by an open host obligation.
func (m *Children) EntryOwesWork(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	if m == nil || m.Runs == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, err
	}
	dec, err := m.entryDelivery(ctx, run, vars, false)
	if err != nil {
		return false, err
	}
	return dec.wakeOwed || dec.hostHeld, nil
}

// WakePhase wakes the coordinator for run at its committed phase entry at most
// once. It records the wake only when the coordinator was woken or held for a
// known reason; missing or unreadable entry evidence returns an error without
// claiming or dispatching.
func (m *Children) WakePhase(ctx context.Context, run *api.WorkflowRun, entryID int64) error {
	if m == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return nil
	}
	if entryID <= 0 {
		return fmt.Errorf("workflow wake missing committed phase entry identity for run %s phase %s", run.ID, run.CurrentPhase)
	}
	if !m.woken.claim(run.ID, entryID) {
		return nil
	}
	hostCtx := runstate.FollowUpContext(ctx)
	if m.EnsurePhaseWork != nil {
		outcome, err := m.EnsurePhaseWork(hostCtx, run, PhaseWorkRequest{
			EntryID:          entryID,
			NudgeCoordinator: true,
		})
		if err != nil || outcome == WakeOutcomeError {
			m.woken.unclaim(run.ID, entryID)
			if err != nil {
				return err
			}
			return fmt.Errorf("workflow wake failed for run %s phase %s", run.ID, run.CurrentPhase)
		}
		return nil
	}
	m.woken.unclaim(run.ID, entryID)
	return nil
}

func (m *Children) reconcileRun(ctx context.Context, runID string, opts reconcileOptions) (*api.WorkflowRun, error) {
	run, _, err := m.reconcileRunWithEntry(ctx, runID, opts)
	return run, err
}

func (m *Children) reconcileRunWithEntry(ctx context.Context, runID string, opts reconcileOptions) (*api.WorkflowRun, int64, error) {
	if m == nil || m.Runs == nil || strings.TrimSpace(runID) == "" {
		return nil, 0, nil
	}
	hostCtx := runstate.FollowUpContext(ctx)
	runID = strings.TrimSpace(runID)
	var last *api.WorkflowRun
	var lastEntryID int64
	changed := false
	for range maxReconcileSteps {
		run, vars, err := m.readParentForChildStart(hostCtx, runID)
		if err != nil {
			return nil, 0, wrapReconcileRunError(runID, err)
		}
		last = run
		if run == nil {
			return nil, 0, nil
		}
		lastEntryID = runstate.PhaseWakeFromVars(vars, run).EntryID
		switch run.Status {
		case api.WorkflowRunStatusPaused:
			if err := m.reconcilePausedRun(hostCtx, run.ID); err != nil {
				return run, lastEntryID, wrapReconcileRunError(run.ID, err)
			}
			return run, lastEntryID, nil
		case api.WorkflowRunStatusComplete, api.WorkflowRunStatusFailed, api.WorkflowRunStatusCanceled, api.WorkflowRunStatusInterrupted:
			m.woken.forget(run.ID)
			parentOpts := opts
			if run.Status == api.WorkflowRunStatusComplete && m.OnRunCompleted != nil {
				m.OnRunCompleted(hostCtx, run)
				parentOpts.announcedChildID = run.ID
			}
			if run.ParentRunID != nil && strings.TrimSpace(*run.ParentRunID) != "" {
				if _, err := m.reconcileRun(hostCtx, strings.TrimSpace(*run.ParentRunID), parentOpts); err != nil {
					return run, lastEntryID, err
				}
			}
			return run, lastEntryID, nil
		case api.WorkflowRunStatusPausedOnChild:
			progressed, err := m.reconcilePausedOnChild(hostCtx, run, vars, opts)
			if err != nil {
				return nil, 0, wrapReconcileRunError(run.ID, err)
			}
			if progressed {
				changed = true
				continue
			}
			return run, lastEntryID, nil
		case api.WorkflowRunStatusRunning:
			progressed, next, nextEntryID, err := m.reconcileRunning(hostCtx, run, vars, opts.wakeUnchanged || changed, opts)
			if err != nil {
				return nil, 0, wrapReconcileRunError(run.ID, err)
			}
			if progressed {
				changed = true
				if next != nil {
					last = next
				}
				if nextEntryID > 0 {
					lastEntryID = nextEntryID
				}
				continue
			}
			if nextEntryID > 0 {
				lastEntryID = nextEntryID
			}
			if next != nil {
				return next, lastEntryID, nil
			}
			return run, lastEntryID, nil
		default:
			return nil, 0, wrapReconcileRunError(run.ID, fmt.Errorf("unexpected workflow run status %q", run.Status))
		}
	}
	return last, lastEntryID, wrapReconcileRunError(runID, fmt.Errorf("reconcile workflow run %s did not settle after %d steps", runID, maxReconcileSteps))
}

func (m *Children) reconcilePausedRun(hostCtx context.Context, runID string) error {
	if m.Cleanup == nil || m.Cleanup.Workers == nil {
		return nil
	}
	unlockVars := m.Vars.Lock(runID)
	defer unlockVars()
	current, err := m.Runs.Get(hostCtx, runID)
	if err != nil {
		return err
	}
	if current == nil || current.Status != api.WorkflowRunStatusPaused {
		return nil
	}
	holds, err := m.Runs.HoldsWorkers(hostCtx, current.ID)
	if err != nil || !holds {
		return err
	}
	occurrenceID := fmt.Sprintf("hold:run:%s:rev:%d", current.ID, current.Revision)
	return m.Cleanup.Workers.ReportWorkersHeldByPause(hostCtx, current.ID, occurrenceID)
}

func (m *Children) reconcilePausedOnChild(hostCtx context.Context, run *api.WorkflowRun, vars map[string]any, opts reconcileOptions) (bool, error) {
	childID := ChildRunIDFromVars(vars)
	if childID == "" {
		return false, fmt.Errorf("workflow run %s is paused on child without child_run.id binding", run.ID)
	}
	child, err := m.Runs.Get(hostCtx, childID)
	if errors.Is(err, runstate.ErrNotFound) {
		return false, fmt.Errorf("workflow run %s is paused on missing child run %s: %w", run.ID, childID, runstate.ErrNotFound)
	}
	if err != nil {
		return false, err
	}
	if child == nil {
		return false, fmt.Errorf("workflow run %s is paused on missing child run %s: %w", run.ID, childID, runstate.ErrNotFound)
	}
	if !child.Status.IsTerminal() {
		childOpts := opts
		childOpts.announcedChildID = ""
		childOpts.activatingInitial = false
		if _, err := m.reconcileRun(hostCtx, child.ID, childOpts); err != nil {
			return false, err
		}
		child, err = m.Runs.Get(hostCtx, childID)
		if err != nil {
			return false, err
		}
		if child == nil || !child.Status.IsTerminal() {
			return false, nil
		}
	}
	m.woken.forget(child.ID)
	if child.Status == api.WorkflowRunStatusComplete && m.OnRunCompleted != nil && child.ID != opts.announcedChildID {
		m.OnRunCompleted(hostCtx, child)
	}
	return m.settleParentForChild(hostCtx, run.ID, child.ID, string(child.Status), "resume_after_child", "child terminal")
}

func (m *Children) initChildRequestVars(
	ctx context.Context,
	parent *api.WorkflowRun,
	parentVars map[string]any,
	req *workflowdef.ManifestRequest,
	vars map[string]any,
) map[string]any {
	var inherited, source string
	if parentRequest, ok := runstate.RequestStateFromVars(parentVars); ok && strings.TrimSpace(parentRequest.Text) != "" {
		inherited = strings.TrimSpace(parentRequest.Text)
		source = "inherited"
	} else if fallback := strings.TrimSpace(req.Default); fallback != "" {
		inherited = fallback
		source = "default"
	}
	if inherited == "" {
		return runstate.InitializeRequestVars(vars, req, "", false)
	}
	if m.ScreenRequest != nil {
		inherited = m.ScreenRequest(ctx, parent.SessionID, inherited)
	}
	return runstate.SetRequestState(vars, req, runstate.RequestStatusResolved, inherited, source, 1, true)
}

func (m *Children) reconcileRunning(hostCtx context.Context, run *api.WorkflowRun, vars map[string]any, mayWake bool, opts reconcileOptions) (bool, *api.WorkflowRun, int64, error) {
	entryID := runstate.PhaseWakeFromVars(vars, run).EntryID
	switch runstate.PhaseEntryStatus(vars) {
	case runstate.PhaseEntryAllowed:
	case runstate.PhaseEntryAwaitingRequest:
		return false, run, entryID, nil
	case runstate.PhaseEntryNeedsInitialActivation:
		if !opts.activatingInitial {
			if m.Requests != nil {
				resumed, err := m.Requests.ResumeResolvedRequestPhase(hostCtx, run)
				if err != nil {
					return false, nil, 0, err
				}
				if resumed {
					updated, updatedVars, getErr := m.readParentForChildStart(hostCtx, run.ID)
					if getErr != nil {
						return false, nil, 0, getErr
					}
					return false, updated, runstate.PhaseWakeFromVars(updatedVars, updated).EntryID, nil
				}
			}
			return false, run, entryID, nil
		}
	}
	if childID := ChildRunIDFromVars(vars); childID != "" {
		if existing, _ := runstate.DotPathString(vars, "child_run.status"); strings.TrimSpace(existing) == "" {
			child, err := m.Runs.Get(hostCtx, childID)
			if err != nil && !errors.Is(err, runstate.ErrNotFound) {
				return false, nil, 0, err
			}
			if child != nil && child.Status.IsTerminal() {
				m.woken.forget(child.ID)
				if child.Status == api.WorkflowRunStatusComplete && m.OnRunCompleted != nil && child.ID != opts.announcedChildID {
					m.OnRunCompleted(hostCtx, child)
				}
				settled, err := m.settleParentForChild(hostCtx, run.ID, child.ID, string(child.Status), "reconcile_child_status", "child terminal")
				return settled, nil, 0, err
			}
		}
	}
	var manifest workflowdef.Manifest
	hasManifest := false
	if m.Resolver != nil {
		resolved, err := m.Resolver.ForRun(hostCtx, run)
		if err != nil {
			return false, nil, 0, err
		}
		manifest, hasManifest = resolved, true
		if def, ok := manifest.PhaseForRun(run, run.CurrentPhase); ok {
			if workflowphases.NeedsPhaseEnterChildInvoke(def, vars) {
				if _, err := m.invokeChild(hostCtx, run.ID, *def.InvokeWorkflow, &def, opts.activatingInitial); err != nil {
					return false, nil, 0, err
				}
				return true, nil, 0, nil
			}
			if !opts.activatingInitial && def.HasOnEnterObligations() && m.Entries != nil && m.Entries.Obligations != nil {
				if m.Sessions == nil {
					return false, nil, 0, fmt.Errorf("session store unavailable for obligation recovery on run %s", run.ID)
				}
				sess, sErr := m.Sessions.Get(hostCtx, run.SessionID)
				if sErr != nil {
					return false, nil, 0, fmt.Errorf("read session for obligation recovery on run %s: %w", run.ID, sErr)
				}
				if sess == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
					return false, nil, 0, fmt.Errorf("workspace path unavailable for obligation recovery on run %s", run.ID)
				}
				if err := m.Entries.Obligations.EnsureOnEnter(hostCtx, run, entryID, sess.WorkspacePath, def); err != nil {
					return false, nil, 0, err
				}
			}
		}
	}
	if m.Phases != nil {
		advOpts := workflowphases.AdvanceOptions{
			InReconcile:        true,
			SuppressWake:       opts.suppressWake,
			ActivatingInitial:  opts.activatingInitial,
			OnCommittedAdvance: opts.onCommittedAdvance,
		}
		var (
			advanced   *api.WorkflowRun
			advEntryID int64
			err        error
		)
		if opts.enteredPhaseOnly {
			if hasManifest {
				advanced, advEntryID, err = m.Phases.ConvergeEnteredPhases(hostCtx, run, manifest, advOpts)
			}
		} else {
			advanced, advEntryID, err = m.Phases.TryAutoAdvanceWithOptions(hostCtx, run.ID, advOpts)
		}
		if err != nil {
			return false, nil, 0, err
		}
		prevEntryID := entryID
		if advEntryID > 0 {
			entryID = advEntryID
		}
		if advanced != nil && (advanced.CurrentPhase != run.CurrentPhase || advanced.Status != run.Status) {
			return true, advanced, entryID, nil
		}
		if advEntryID > 0 && advEntryID != prevEntryID {
			if refreshed, refreshedVars, readErr := m.readParentForChildStart(hostCtx, run.ID); readErr == nil && refreshed != nil {
				run = refreshed
				vars = refreshedVars
			}
		}
		if advanced != nil {
			run = advanced
		}
	}
	if m.EnsurePhaseWork != nil && !runstate.IsAmbientRun(run) {
		allowNudge := false
		if !opts.suppressWake {
			dec, err := m.entryDelivery(hostCtx, run, vars, mayWake)
			if err != nil {
				return false, nil, 0, err
			}
			if dec.wakeOwed {
				allowNudge = m.woken.claim(run.ID, entryID)
			}
		}
		outcome, err := m.EnsurePhaseWork(hostCtx, run, PhaseWorkRequest{
			EntryID:             entryID,
			NudgeCoordinator:    allowNudge,
			ActivatingInitial:   opts.activatingInitial,
			FromReconcile:       true,
			CancelPrecedingTurn: opts.cancelPrecedingTurn,
		})
		if err != nil || outcome == WakeOutcomeError {
			if allowNudge {
				m.woken.unclaim(run.ID, entryID)
			}
			if err != nil {
				return false, nil, 0, err
			}
			return false, nil, 0, fmt.Errorf("ensure workflow phase work failed for run %s phase %s", run.ID, run.CurrentPhase)
		}
	}
	return false, run, entryID, nil
}

func (m *Children) settleParentForChild(
	ctx context.Context,
	parentID, childID, childStatus, resumeAction, resumeDetail string,
) (bool, error) {
	if m == nil || strings.TrimSpace(parentID) == "" || strings.TrimSpace(childID) == "" {
		return false, nil
	}
	status := strings.TrimSpace(childStatus)
	unlockVars := m.Vars.Lock(parentID)
	parent, settled, publish, err := m.settleParentForChildLocked(ctx, parentID, childID, status, resumeAction, resumeDetail)
	unlockVars()
	if err != nil {
		return false, err
	}
	if publish {
		m.Publication.PublishSession(ctx, parent)
	}
	return settled, nil
}

func (m *Children) settleParentForChildLocked(
	ctx context.Context,
	parentID, childID, status, resumeAction, resumeDetail string,
) (*api.WorkflowRun, bool, bool, error) {
	parent, err := m.Runs.Get(ctx, parentID)
	if err != nil {
		return nil, false, false, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, parentID)
	if err != nil {
		return nil, false, false, err
	}
	if ChildRunIDFromVars(vars) != childID {
		return parent, false, false, nil
	}
	switch parent.Status {
	case api.WorkflowRunStatusPausedOnChild:
		vars = SetChildRunStatusVar(vars, status)
		vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
			EntryID:       parent.Revision + 1,
			Kind:          runstate.PhaseWakeResume,
			Phase:         parent.CurrentPhase,
			PreviousPhase: parent.CurrentPhase,
			WakeOwed:      true,
		})
		parent.Status = api.WorkflowRunStatusRunning
		parent.UpdatedAt = time.Now().UTC()
		boundary := runstate.NewCommandBoundary(parent, parent.Revision, "resumed", parent.CurrentPhase, resumeDetail)
		payload := struct{ ChildID, Status string }{childID, status}
		if err := m.Journal.Commit(ctx, parent, resumeAction, payload, vars, &boundary, "", runstate.WorkerMutation{}, nil); err != nil {
			return nil, false, false, err
		}
		return parent, true, true, nil
	case api.WorkflowRunStatusRunning:
		if existing, _ := runstate.DotPathString(vars, "child_run.status"); strings.TrimSpace(existing) == "" {
			vars = SetChildRunStatusVar(vars, status)
			parent.UpdatedAt = time.Now().UTC()
			boundary := runstate.NewCommandBoundary(parent, parent.Revision, "child_reconciled", parent.CurrentPhase, resumeDetail)
			payload := struct{ ChildID, Status string }{childID, status}
			if err := m.Journal.Commit(ctx, parent, "reconcile_child_status", payload, vars, &boundary, "", runstate.WorkerMutation{}, nil); err != nil {
				return nil, false, false, err
			}
			return parent, true, true, nil
		}
		return parent, false, false, nil
	case api.WorkflowRunStatusPaused, api.WorkflowRunStatusComplete, api.WorkflowRunStatusFailed, api.WorkflowRunStatusCanceled, api.WorkflowRunStatusInterrupted:
		return parent, false, false, nil
	default:
		return nil, false, false, fmt.Errorf("unexpected workflow run status %q", parent.Status)
	}
}

// RecoverOpenRuns reconciles every open workflow run at startup, holding any
// run whose stored state cannot be read or resumed so startup continues.
func (m *Children) RecoverOpenRuns(ctx context.Context) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	seen := make(map[string]struct{})
	reconcileList := func(runs []api.WorkflowRun) {
		for i := range runs {
			if _, dup := seen[runs[i].ID]; dup {
				continue
			}
			seen[runs[i].ID] = struct{}{}
			if _, err := m.reconcileRun(ctx, runs[i].ID, reconcileOptions{wakeUnchanged: false}); err != nil {
				target := &runs[i]
				var recErr *reconcileRunError
				if errors.As(err, &recErr) && recErr.runID != "" && recErr.runID != target.ID {
					if loaded, loadErr := m.Runs.Get(ctx, recErr.runID); loadErr == nil && loaded != nil {
						target = loaded
					}
				}
				m.holdUnrecoverableRun(ctx, target, err)
			}
		}
	}
	paused, err := m.Runs.ListPausedOnChild(ctx)
	if err != nil {
		return err
	}
	reconcileList(paused)
	running, err := m.Runs.ListRunning(ctx)
	if err != nil {
		return err
	}
	reconcileList(running)
	pausedHolding, err := m.Runs.ListPausedHoldingWorkers(ctx)
	if err != nil {
		return err
	}
	for i := range pausedHolding {
		if _, dup := seen[pausedHolding[i].ID]; dup {
			continue
		}
		seen[pausedHolding[i].ID] = struct{}{}
		if _, err := m.ReconcileRun(ctx, pausedHolding[i].ID); err != nil {
			slog.WarnContext(ctx, "workflow recovery could not report held workers for paused run",
				"run_id", pausedHolding[i].ID, "error", err)
		}
	}
	return nil
}

func (m *Children) holdUnrecoverableRun(ctx context.Context, run *api.WorkflowRun, cause error) {
	if m == nil || run == nil || cause == nil {
		return
	}
	slog.WarnContext(ctx, "workflow recovery held run",
		"run_id", run.ID, "phase", run.CurrentPhase, "status", run.Status, "error", cause)
	if m.Journal == nil {
		return
	}
	unlockVars := m.Vars.Lock(run.ID)
	defer unlockVars()
	current, err := m.Runs.Get(ctx, run.ID)
	if err != nil || current == nil || current.Status.IsTerminal() {
		return
	}
	now := time.Now().UTC()
	reason := PauseReasonRecoveryHeld
	current.Status = api.WorkflowRunStatusPaused
	current.PauseReason = reason
	current.PausedAt = &now
	current.UpdatedAt = now
	boundary := runstate.NewCommandBoundary(current, current.Revision, "paused", current.CurrentPhase, reason)
	if err := m.Journal.Commit(ctx, current, "recovery_hold", struct{ Reason string }{Reason: reason}, nil, &boundary, "", runstate.WorkerMutation{HoldPending: true}, nil); err != nil {
		slog.WarnContext(ctx, "workflow recovery could not persist hold", "run_id", current.ID, "error", err)
		return
	}
	m.Publication.PublishSession(ctx, current)
}
