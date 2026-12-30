package presentation

import (
	"context"
	"fmt"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowintake "github.com/lycaon/lycaon/internal/workflow/intake"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"log/slog"
	"strings"
)

// ComputeSessionUI derives host-managed session chrome for GET /sessions/{id}.
func (m *Runs) ComputeSessionUI(ctx context.Context, sessionID string) (*api.SessionUiState, error) {
	if m == nil {
		return nil, nil
	}
	ui := &api.SessionUiState{}
	pending, err := m.pendingWorkflowStart(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	ui.PendingWorkflowStart = pending
	return ui, nil
}

// ComputeRunUI derives host-managed workflow chrome for Den and assistants.
func (m *Runs) ComputeRunUI(ctx context.Context, run *api.WorkflowRun) (*api.WorkflowRunUi, error) {
	if m == nil || run == nil {
		return nil, nil
	}
	ui := &api.WorkflowRunUi{}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	summary := manifest.Summary()
	ui.Definition = &summary
	ui.Request = manifest.Request.Summary()
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	ui.CurrentPhaseLabel = strings.TrimSpace(phase.ActivityLabel)
	if ui.CurrentPhaseLabel == "" {
		return nil, fmt.Errorf("workflow %q phase %q has no activity label", run.WorkflowID, run.CurrentPhase)
	}
	// A terminal phase can remain running until the next advance.
	ui.PhaseTerminal = phase.Terminal
	ui.WaitsForUnread = string(m.UnreadWaits.Of(run.ID))
	var vars map[string]any
	if v, err := m.Reader.GetScaffoldVars(ctx, run.ID); err == nil {
		vars = v
		ui.RequestState, _ = runstate.RequestStateFromVars(vars)
		m.Asks.ReconcileCoordinatorAskProjection(ctx, run.SessionID, vars)
		if approval, err := m.Approvals.CurrentApproval(ctx, run, vars); err != nil {
			// The run view stays; an approval that cannot be evaluated is not offered.
			slog.WarnContext(ctx, "evaluate workflow approval", "run_id", run.ID, "error", err)
		} else {
			ui.HumanApprovalAwaiting = approval.Awaiting()
			ui.BlueprintMissing = approval.Missing
		}
		if pf, ok := runstate.PendingFeedbackFromVars(vars); ok {
			pf = enrichPendingDecisionProjection(pf, run, vars, manifest)
			ui.PendingFeedback = &pf
		}
	}
	if err := m.attachChoiceTransitionsFromManifest(ctx, run, ui, manifest); err != nil {
		return nil, err
	}
	ui.ReportAvailable = reportAvailable(run, manifest, vars)
	ui.PhaseObligations = m.Obligations.Status(ctx, run, phase)
	ui.TopologyLegs = m.topologyLegsUI(ctx, run, manifest)
	if !runstate.RunHasBlueprint(run) || m.BlueprintGetter == nil {
		return ui, nil
	}
	plan, err := m.BlueprintGetter.Get(ctx, run.ProjectID, strings.TrimSpace(run.BlueprintPath))
	if err == nil && plan != nil {
		at := plan.UpdatedAt.UTC()
		ui.PlanRevisionAt = &at
	}
	return ui, nil
}

// enrichPendingDecisionProjection attaches effective cardinality, allow_other,
// and fallback options from the workflow manifest or intake catalog for declared
// user_decision latches (including existing stored runs whose vars omit options),
// without modifying persisted vars or clobbering coordinator asks.
func enrichPendingDecisionProjection(
	pf api.PendingFeedback,
	run *api.WorkflowRun,
	vars map[string]any,
	manifest workflowdef.Manifest,
) api.PendingFeedback {
	if _, isCoordinatorAsk := runstate.CoordinatorAskPendingFromVars(vars); isCoordinatorAsk {
		return pf
	}
	if !runstate.DecisionPending(vars, pf.PhaseID) {
		return pf
	}
	if def, hasPhase := manifest.PhaseByID(pf.PhaseID); hasPhase && def.OnEnter.RequestUserFeedback != nil {
		fb := def.OnEnter.RequestUserFeedback
		pf.ResponseType = fb.ResolvedResponseType()
		pf.AllowOther = fb.AllowOther
		if len(pf.Options) == 0 && len(fb.Options) > 0 {
			pf.Options = append([]string(nil), fb.Options...)
		}
		return pf
	}
	if len(pf.Options) == 0 {
		if cur, hasCur := manifest.PhaseByID(run.CurrentPhase); hasCur && runstate.IntakeContainsKey(cur, pf.PhaseID) {
			if catalog, err := workflowintake.Bundled(); err == nil {
				if q, ok := catalog.Get(pf.PhaseID); ok && len(q.Options) > 0 {
					pf.Options = append([]string(nil), q.Options...)
				}
			}
		}
	}
	return pf
}

// Unavailable topology details leave the rest of the run view intact.
func (m *Runs) topologyLegsUI(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest) []api.WorkflowTopologyLeg {
	topologyID := strings.TrimSpace(manifest.Topology)
	if m.TopologyLegs == nil || topologyID == "" {
		return nil
	}
	legs, err := m.TopologyLegs.RunTopologyLegs(ctx, run, topologyID, manifest.TopologyStagePhases())
	if err != nil {
		slog.WarnContext(ctx, "project workflow topology legs", "run_id", run.ID, "topology", topologyID, "error", err)
		return nil
	}
	return legs
}

func (m *Runs) attachChoiceTransitionsFromManifest(ctx context.Context, run *api.WorkflowRun, ui *api.WorkflowRunUi, manifest workflowdef.Manifest) error {
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return err
	}
	if len(def.Transitions) == 0 {
		return nil
	}
	for _, edge := range def.Transitions {
		if !workflowdef.TransitionActorAllowed(edge, workflowdef.TransitionActorHuman) {
			continue
		}
		eval := m.Choices.EvaluateTransition(ctx, run, workflowphases.TransitionRequest{
			EdgeID: edge.ID,
			Actor:  workflowdef.TransitionActorHuman,
		})
		if check, refused := eval.Refusal(); refused && check.Reason.IsEvaluationError() {
			return check.Refusal()
		}
		label := strings.TrimSpace(edge.Label)
		if label == "" {
			label = edge.ID
		}
		ui.ChoiceTransitions = append(ui.ChoiceTransitions, api.ChoiceTransitionUi{
			ID:    edge.ID,
			Label: label,
			Armed: eval.Met(),
		})
	}
	return nil
}

func (m *Runs) pendingWorkflowStart(ctx context.Context, sessionID string) (*api.PendingWorkflowStart, error) {
	active, err := m.Reader.ActiveBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if active != nil {
		return nil, nil
	}
	if m.Scaffold == nil {
		return nil, nil
	}
	wfID, ver, presetID, ok, err := m.Scaffold.ProposedStart(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if !m.Resolver.Overlay.CatalogStartable(wfID, ver) {
		return nil, nil
	}
	label := m.catalogWorkflowLabel(wfID, ver)
	if presetID != "" {
		if preset, _, ok := m.Resolver.Overlay.PresetByID(wfID, ver, presetID); ok {
			if name := strings.TrimSpace(preset.Name); name != "" {
				label = name
			}
		}
	}
	return &api.PendingWorkflowStart{
		WorkflowID:      wfID,
		WorkflowVersion: ver,
		PresetID:        presetID,
		Label:           label,
	}, nil
}

func (m *Runs) catalogWorkflowLabel(workflowID, version string) string {
	if m != nil && m.Resolver.Overlay != nil {
		if mf, err := m.Resolver.Overlay.Get(workflowID, version); err == nil {
			if name := strings.TrimSpace(mf.Name); name != "" {
				return name
			}
		}
	}
	return workflowID
}

// AttachRunUI sets run.UI in place when computable.
func (m *Runs) AttachRunUI(ctx context.Context, run *api.WorkflowRun) error {
	if run == nil {
		return nil
	}
	ui, err := m.ComputeRunUI(ctx, run)
	if err != nil {
		return err
	}
	run.UI = ui
	return nil
}

type Runs struct {
	Reader          runstate.RunsRepository
	Resolver        *workflowcatalog.Resolver
	Scaffold        StartProposal
	Asks            AskProjection
	BlueprintGetter workflowblueprintfiles.Getter
	TopologyLegs    TopologyLegSource
	Obligations     ObligationStatus
	Choices         ChoiceTransitions
	Approvals       HumanApprovals
	UnreadWaits     *runstate.UnreadWaits
}
