package workflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Approvals struct {
	Runs                       runstate.RunsRepository
	State                      runstate.StateRepository
	Records                    runstate.BlueprintsRepository
	Vars                       *runstate.Variables
	Resolver                   *catalog.Resolver
	Sessions                   SessionReader
	Getter                     workflowblueprintfiles.Getter
	Registry                   *conditions.ConditionRegistry
	Phases                     *workflowphases.Service
	Settlement                 *Children
	CaptureTurnForContinuation func(sessionID string) func()
}

// ApprovePlan binds approval to the reviewed bytes and revision.
func (m *Approvals) ApprovePlan(ctx context.Context, projectID, blueprintPath, projectDir, runID string, expectedRevision int64, expectedDigest string) (*api.WorkflowRun, error) {
	if m == nil || m.Getter == nil {
		return nil, fmt.Errorf("workflow blueprint approval not configured")
	}
	projectID = strings.TrimSpace(projectID)
	blueprintPath = strings.TrimSpace(blueprintPath)
	runID = strings.TrimSpace(runID)
	target, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.ProjectID != projectID || strings.TrimSpace(target.BlueprintPath) != blueprintPath {
		return nil, runstate.ErrNoActiveRun
	}
	bp, err := m.Getter.Get(ctx, target.ProjectID, target.BlueprintPath)
	if err != nil {
		return nil, err
	}
	digest := workflowdef.HashBlueprintContent(bp.Content)
	if strings.TrimSpace(expectedDigest) == "" || digest != strings.TrimSpace(expectedDigest) {
		return nil, runstate.ErrBlueprintApprovalConflict
	}
	matched, err := m.Records.BlueprintApprovalMatches(ctx, target.ProjectID, target.BlueprintPath, target.ID, expectedRevision, digest)
	if err != nil {
		return nil, err
	}
	if matched {
		actionoutcome.MarkReplay(ctx)
		if m.Settlement != nil && (!target.Status.IsTerminal() || workflowdef.RunHasParent(target)) {
			reconciled, recErr := m.Settlement.ReconcileRun(runstate.FollowUpContext(ctx), target.ID)
			if recErr != nil {
				return target, recErr
			}
			if reconciled != nil {
				return reconciled, nil
			}
		}
		return target, nil
	}
	active, err := m.Runs.ActiveByProjectForBlueprint(ctx, projectID, blueprintPath)
	if err != nil {
		return nil, err
	}
	if active == nil || active.ID != runID {
		return nil, runstate.ErrNoActiveRun
	}
	if expectedRevision < 1 || active.Revision != expectedRevision {
		return nil, fmt.Errorf("%w: run %s expected revision %d, actual %d", runstate.ErrRevisionConflict, active.ID, expectedRevision, active.Revision)
	}
	ctx = runstate.WithApprovalChannel(runstate.WithExpectedRevision(ctx, expectedRevision), runstate.ApprovalChannelAPI)
	return m.SyncHumanApproval(ctx, active.ID, projectDir, expectedDigest)
}

func (m *Approvals) SyncHumanApproval(ctx context.Context, runID, projectDir, expectedDigest string) (*api.WorkflowRun, error) {
	if m == nil || strings.TrimSpace(runID) == "" {
		return nil, nil
	}
	if strings.TrimSpace(expectedDigest) == "" {
		return nil, runstate.ErrBlueprintApprovalConflict
	}
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if def.HumanApproval == nil {
		if def.InvokeWorkflow == nil || def.InvokeWorkflow.Blueprint != workflowdef.ChildBlueprintInherit {
			return run, nil
		}
		approvalPhase, found := approvalPhaseForInheritedBlueprint(manifest)
		if !found {
			return run, nil
		}
		return m.recordHumanApproval(ctx, runID, projectDir, expectedDigest, approvalPhase)
	}
	return m.recordHumanApproval(ctx, runID, projectDir, expectedDigest, def)
}

func approvalPhaseForInheritedBlueprint(manifest workflowdef.Manifest) (workflowdef.PhaseDef, bool) {
	for _, p := range manifest.PhaseDefs {
		if p.HumanApproval != nil {
			return p, true
		}
	}
	return workflowdef.PhaseDef{}, false
}

func (m *Approvals) recordHumanApproval(ctx context.Context, runID, projectDir, expectedDigest string, phase workflowdef.PhaseDef) (*api.WorkflowRun, error) {
	unlockVars := m.Vars.Lock(runID)
	varsUnlocked := false
	defer func() {
		if !varsUnlocked {
			unlockVars()
		}
	}()
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := runstate.VerifyExpectedRevision(ctx, run); err != nil {
		return nil, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, runID)
	if err != nil {
		return nil, err
	}
	approval, err := m.evaluateApproval(ctx, run, phase, vars, projectDir)
	if err != nil {
		return nil, err
	}
	if !approval.Ready {
		return run, runstate.ErrHumanApprovalNotReady
	}
	approvalDigest := workflowdef.HashBlueprintContent(approval.Content)
	if approvalDigest != strings.TrimSpace(expectedDigest) {
		return nil, runstate.ErrBlueprintApprovalConflict
	}
	vars = recordApprovalInVars(vars, approvalDigest)
	channel := runstate.ApprovalChannel(ctx)
	if strings.TrimSpace(channel) == "" {
		channel = runstate.ApprovalChannelChat
	}
	var cancelPreceding func()
	if m.CaptureTurnForContinuation != nil {
		cancelPreceding = m.CaptureTurnForContinuation(run.SessionID)
	}
	if err := m.Records.CommitBlueprintApproval(ctx, run, projectDir, vars, approvalDigest, channel); err != nil {
		return nil, err
	}
	unlockVars()
	varsUnlocked = true
	followUpCtx := runstate.FollowUpContext(ctx)
	if m.Settlement != nil {
		return m.Settlement.ReconcileRunWithAdvanceHook(followUpCtx, runID, cancelPreceding)
	}
	advanced, _, err := m.Phases.TryAutoAdvanceWithOptions(followUpCtx, runID, workflowphases.AdvanceOptions{
		OnCommittedAdvance: cancelPreceding,
	})
	return advanced, err
}

func (m *Approvals) InheritedMatches(
	ctx context.Context,
	parent *api.WorkflowRun,
	projectDir string,
	path string,
) (bool, error) {
	if m == nil || m.Runs == nil || parent == nil || strings.TrimSpace(path) == "" {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, parent.ID)
	if err != nil {
		return false, err
	}
	hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash")
	if !ok || !conditions.DotPathTruthy(vars, "human_approval.issued") {
		return false, nil
	}
	content, err := workflowblueprintfiles.ResolveContent(ctx, parent, projectDir, path)
	if err != nil {
		return false, err
	}
	return workflowdef.HumanApprovalContentMatches(hash, content), nil
}

func (m *Approvals) InheritedApprovalSnapshot(
	ctx context.Context,
	child *api.WorkflowRun,
) *inject.BlueprintApprovalView {
	if m == nil || child == nil || child.ParentRunID == nil {
		return nil
	}
	view := &inject.BlueprintApprovalView{
		Origin:      "inherited",
		ParentRunID: strings.TrimSpace(*child.ParentRunID),
		Status:      "invalid",
	}
	parent, err := m.Runs.Get(ctx, view.ParentRunID)
	if err != nil || parent == nil {
		return view
	}
	sess, err := m.Sessions.Get(ctx, child.SessionID)
	if err != nil || sess == nil {
		return view
	}
	approved, err := m.InheritedMatches(
		ctx,
		parent,
		sess.WorkspacePath,
		strings.TrimSpace(child.BlueprintPath),
	)
	if err == nil && approved {
		view.Status = "approved"
	}
	return view
}

// recordApprovalInVars records approval of the blueprint content with digest.
func recordApprovalInVars(vars map[string]any, digest string) map[string]any {
	vars = runstate.SetHumanApprovalIssued(vars, true)
	vars = runstate.SetHumanApprovalHash(vars, digest)
	return runstate.SatisfyGateInVars(vars, "human_approval")
}

func (m *Approvals) currentPhaseHasHumanApproval(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return false, err
	}
	phase, err := manifest.CurrentPhase(run)
	return phase.HumanApproval != nil, err
}

func (m *Approvals) AutoApproveOnPhase(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, def workflowdef.PhaseDef, vars map[string]any) (map[string]any, error) {
	if def.HumanApproval == nil || !runstate.ParameterIsTrue(vars, "auto_approve") {
		return vars, nil
	}
	projectDir := ""
	if m.Sessions != nil {
		sess, err := m.Sessions.Get(ctx, run.SessionID)
		if err != nil {
			return nil, fmt.Errorf("auto_approve blueprint: %w", err)
		}
		if sess != nil {
			projectDir = sess.WorkspacePath
		}
	}
	approval, err := m.evaluateApproval(ctx, run, def, vars, projectDir)
	if err != nil {
		return nil, fmt.Errorf("auto_approve blueprint: %w", err)
	}
	if !approval.Ready {
		return vars, nil
	}
	return recordApprovalInVars(vars, workflowdef.HashBlueprintContent(approval.Content)), nil
}
