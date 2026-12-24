package runtime

import (
	"context"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"slices"
	"strings"
)

// PolicySnapshot captures the active revision and its resolved policy once.
func (m *SessionPolicy) PolicySnapshot(ctx context.Context, sessionID string) (toolpolicy.WorkflowSnapshot, error) {
	if m == nil || sessionID == "" {
		return toolpolicy.WorkflowSnapshot{}, nil
	}
	run, vars, err := m.Runs.ActiveStateBySession(ctx, sessionID)
	if err != nil {
		return toolpolicy.WorkflowSnapshot{}, runstate.Unread("active workflow run", err)
	}
	if runstate.IsAmbientRun(run) {
		mode, err := m.sessionMode(ctx, sessionID)
		if err != nil {
			return toolpolicy.WorkflowSnapshot{}, err
		}
		if mode == api.SessionModeAsk {
			run = nil
		}
	}
	if run == nil {
		return toolpolicy.WorkflowSnapshot{AllowedAgents: spawn.AmbientAllowedAgents()}, nil
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return toolpolicy.WorkflowSnapshot{}, runstate.Unread("workflow of run", err)
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return toolpolicy.WorkflowSnapshot{}, runstate.Unread("phase of run", err)
	}
	out := toolpolicy.WorkflowSnapshot{Phase: run.CurrentPhase, ReviewLoopActive: phase.ReviewLoop != nil, PhaseHumanApproval: phase.HumanApproval != nil, AllowedAgents: m.RosterFor(run, manifest), ManifestRules: slices.Clone(manifest.Rules), Vars: vars, RunID: run.ID, WorkflowID: run.WorkflowID, RunStatus: run.Status, BlueprintPath: strings.TrimSpace(run.BlueprintPath)}
	if out.PlanMilestones, err = manifest.PlanMilestones(); err != nil {
		return toolpolicy.WorkflowSnapshot{}, err
	}
	if m.Blueprints != nil {
		out.PlanContent, err = m.Blueprints.PolicyContent(ctx, run.ProjectID, out.BlueprintPath)
	}
	if err != nil {
		return toolpolicy.WorkflowSnapshot{}, err
	}
	return out, nil
}
