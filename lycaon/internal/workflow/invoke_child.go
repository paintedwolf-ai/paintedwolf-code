package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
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
	ReviewSpawnFilter func(context.Context, string, string, []string) []string
	OnRunCompleted    func(context.Context, *api.WorkflowRun)
	ScreenRequest     func(context.Context, string, string) string
}

// InvokeChild starts a child workflow run for parentRunID and pauses the parent
// on its current phase.
func (m *Children) InvokeChild(ctx context.Context, parentRunID string, spec workflowdef.InvokeWorkflowSpec) (*api.WorkflowRun, error) {
	return m.invokeChild(ctx, parentRunID, spec, nil)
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

func phaseEnterInvokePending(parent *api.WorkflowRun, def workflowdef.PhaseDef, vars map[string]any) bool {
	return parent != nil &&
		parent.Status == api.WorkflowRunStatusRunning &&
		parent.CurrentPhase == def.ID &&
		workflowphases.NeedsPhaseEnterChildInvoke(def, vars)
}

func (m *Children) invokeChild(
	ctx context.Context,
	parentRunID string,
	spec workflowdef.InvokeWorkflowSpec,
	phaseEnterDef *workflowdef.PhaseDef,
) (*api.WorkflowRun, error) {
	if m == nil || m.Runs == nil {
		return nil, fmt.Errorf("workflow manager required")
	}
	parent, parentVars, err := m.readParentForChildStart(ctx, parentRunID)
	if err != nil {
		return nil, err
	}
	if phaseEnterDef != nil && !phaseEnterInvokePending(parent, *phaseEnterDef, parentVars) {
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
		var inherited, source string
		if parentRequest, ok := runstate.RequestStateFromVars(parentVars); ok && strings.TrimSpace(parentRequest.Text) != "" {
			inherited = strings.TrimSpace(parentRequest.Text)
			source = "inherited"
		} else if fallback := strings.TrimSpace(childManifest.Request.Default); fallback != "" {
			inherited = fallback
			source = "default"
		}
		if inherited != "" {
			if m.ScreenRequest != nil {
				inherited = m.ScreenRequest(ctx, parent.SessionID, inherited)
			}
			vars = runstate.SetRequestState(vars, childManifest.Request, runstate.RequestStatusResolved, inherited, source, 1, true)
		} else {
			vars = runstate.InitializeRequestVars(vars, childManifest.Request, "", false)
		}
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
	parentVars = SetChildRunIDVar(parentVars, childRun.ID)
	mutation := runstate.ChildStartMutation{ManifestYAML: snapshot, ProjectDir: projectDir, Vars: vars, ParentVars: parentVars, Messages: messages,
		Posture: runstate.MutationPosture(childRun, vars, workflowdef.StartPosture(childManifest, childRun.CurrentPhase))}
	if err := m.Starts.StartChild(ctx, parent, childRun, mutation); err != nil {
		if phaseEnterDef != nil && errors.Is(err, runstate.ErrRevisionConflict) {
			current, currentVars, readErr := m.readParentForChildStart(ctx, parentRunID)
			if readErr == nil && !phaseEnterInvokePending(current, *phaseEnterDef, currentVars) {
				return nil, nil
			}
		}
		return nil, err
	}
	var enterErr error
	if def, ok := childManifest.PhaseByID(childRun.CurrentPhase); ok && !terminalSink {
		m.Entries.Trigger(ctx, childRun, projectDir, def)
		if m.Phases.PhaseEnterHook != nil {
			enterErr = m.Phases.PhaseEnterHook(ctx, &workflowphases.RunContext{
				SessionID:       childRun.SessionID,
				RunID:           childRun.ID,
				WorkflowID:      childRun.WorkflowID,
				WorkflowVersion: childRun.WorkflowVersion,
				Phase:           childRun.CurrentPhase,
			}, def)
		}
	}
	m.Publication.Publish(ctx, sess, childRun)
	if terminalSink {
		if err := m.ReconcileTerminalRun(ctx, childRun); err != nil {
			return nil, err
		}
		return childRun, nil
	}
	m.Publication.PublishSession(ctx, parent)
	if enterErr != nil {
		return nil, enterErr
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

func (m *Children) InvokeOnPhaseEnter(ctx context.Context, parent *api.WorkflowRun, def workflowdef.PhaseDef) error {
	if m == nil || parent == nil || def.InvokeWorkflow == nil {
		return nil
	}
	trigger := def.InvokeTrigger
	if trigger == "" {
		trigger = workflowdef.InvokeTriggerPhaseEnter
	}
	if trigger != workflowdef.InvokeTriggerPhaseEnter {
		return nil
	}
	_, invokeErr := m.invokeChild(ctx, parent.ID, *def.InvokeWorkflow, &def)
	reloaded, reloadErr := m.Runs.Get(ctx, parent.ID)
	if reloadErr == nil && reloaded != nil {
		parent.Status = reloaded.Status
		parent.UpdatedAt = reloaded.UpdatedAt
	}
	if invokeErr != nil {
		return invokeErr
	}
	if reloadErr != nil {
		return reloadErr
	}
	return nil
}

// ReconcileTerminalRun resumes any parent and announces committed completion.
func (m *Children) ReconcileTerminalRun(ctx context.Context, child *api.WorkflowRun) error {
	if m == nil || child == nil {
		return nil
	}
	defer func() {
		if child.Status == api.WorkflowRunStatusComplete && m.OnRunCompleted != nil {
			m.OnRunCompleted(context.WithoutCancel(ctx), child)
		}
	}()
	parent, matched, err := m.settleParentForChild(ctx, child, string(child.Status), "resume_after_child", "child terminal")
	if err != nil || !matched || parent == nil {
		return err
	}
	if child.Status == api.WorkflowRunStatusComplete {
		for i := 0; i < 3; i++ {
			parent, err = m.Runs.Get(ctx, parent.ID)
			if err != nil {
				return err
			}
			if parent.Status.IsTerminal() {
				return nil
			}
			if _, err := m.Phases.TryAutoAdvance(ctx, parent.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Children) settleParentForChild(
	ctx context.Context,
	child *api.WorkflowRun,
	childStatus string,
	resumeAction string,
	resumeDetail string,
) (*api.WorkflowRun, bool, error) {
	if m == nil || child == nil || child.ParentRunID == nil {
		return nil, false, nil
	}
	parentID := strings.TrimSpace(*child.ParentRunID)
	if parentID == "" {
		return nil, false, nil
	}
	status := strings.TrimSpace(childStatus)
	if status == "" {
		status = string(child.Status)
	}
	unlockVars := m.Vars.Lock(parentID)
	parent, matched, publish, err := m.settleParentForChildLocked(ctx, parentID, child.ID, status, resumeAction, resumeDetail)
	unlockVars()
	if err != nil {
		return nil, false, err
	}
	if publish {
		m.Publication.PublishSession(ctx, parent)
	}
	return parent, matched, nil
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
		return parent, true, false, nil
	default:
		return parent, false, false, nil
	}
}

// RecoverTerminalChildren closes the commit window between a child becoming
// terminal and the corresponding paused parent being resumed, and retries any
// phase-entry child workflow invocation whose initial start failed. Failures
// belonging to one run hold that run with its reason so other runs and startup
// continue.
func (m *Children) RecoverTerminalChildren(ctx context.Context) error {
	parents, err := m.Runs.ListPausedOnChild(ctx)
	if err != nil {
		return err
	}
	for i := range parents {
		vars, varsErr := m.Runs.GetScaffoldVars(ctx, parents[i].ID)
		if varsErr != nil {
			m.holdUnrecoverableRun(ctx, &parents[i], varsErr)
			continue
		}
		childID := ChildRunIDFromVars(vars)
		if childID == "" {
			continue
		}
		child, childErr := m.Runs.Get(ctx, childID)
		if errors.Is(childErr, runstate.ErrNotFound) {
			child, childErr = nil, nil
		}
		if childErr != nil {
			m.holdUnrecoverableRun(ctx, &parents[i], childErr)
			continue
		}
		if child == nil || !child.Status.IsTerminal() {
			continue
		}
		if handleErr := m.ReconcileTerminalRun(ctx, child); handleErr != nil {
			m.holdUnrecoverableRun(ctx, &parents[i], handleErr)
			continue
		}
	}
	return m.recoverPendingPhaseChildInvocations(ctx)
}

func (m *Children) recoverPendingPhaseChildInvocations(ctx context.Context) error {
	if m.Resolver == nil {
		return nil
	}
	running, err := m.Runs.ListRunning(ctx)
	if err != nil {
		return err
	}
	for i := range running {
		if running[i].ParentRunID != nil && strings.TrimSpace(*running[i].ParentRunID) != "" {
			continue
		}
		manifest, manifestErr := m.Resolver.ForRun(ctx, &running[i])
		if manifestErr != nil {
			m.holdUnrecoverableRun(ctx, &running[i], manifestErr)
			continue
		}
		def, ok := manifest.PhaseForRun(&running[i], running[i].CurrentPhase)
		if !ok {
			continue
		}
		vars, varsErr := m.Runs.GetScaffoldVars(ctx, running[i].ID)
		if varsErr != nil {
			m.holdUnrecoverableRun(ctx, &running[i], varsErr)
			continue
		}
		if !workflowphases.NeedsPhaseEnterChildInvoke(def, vars) {
			continue
		}
		if invokeErr := m.InvokeOnPhaseEnter(ctx, &running[i], def); invokeErr != nil {
			m.holdUnrecoverableRun(ctx, &running[i], invokeErr)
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

func (m *Children) ResumeParentAfterChildExit(ctx context.Context, child *api.WorkflowRun, childStatus string) (*api.WorkflowRun, error) {
	parent, _, err := m.settleParentForChild(ctx, child, childStatus, "resume_after_child_exit", "child exit")
	return parent, err
}
