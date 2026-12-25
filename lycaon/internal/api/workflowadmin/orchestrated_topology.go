package workflowadmin

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Topology) StartOrchestratedTopologyForRun(ctx context.Context, sessionID string, run *wire.WorkflowRun) {
	if s == nil || s.Orchestrator == nil || s.Requests == nil || run == nil {
		return
	}
	// Workflow bytes come from the resolved catalog.
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return
	}
	manifest, err := orchestration.LoadWorkflowManifest(catalog, run.WorkflowID, run.WorkflowVersion)
	if err != nil || strings.TrimSpace(manifest.TopologyID) == "" {
		return
	}
	// Start only after the bound phase becomes active.
	if !manifest.BoundPhases[strings.TrimSpace(run.CurrentPhase)] {
		return
	}
	ready, err := s.Requests.TopologyRequestReady(ctx, run.ID)
	if err != nil || !ready {
		return
	}

	sess, err := s.SessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return
	}
	if _, active := s.activeTopologyRuns.LoadOrStore(run.ID, struct{}{}); active {
		return
	}
	ctx, release := actionoutcome.Producer(ctx)
	s.background.Go(ctx, func(runCtx context.Context) {
		defer release()
		defer s.activeTopologyRuns.Delete(run.ID)
		_, runErr := s.Orchestrator.Run(runCtx, orchestration.RunRequest{
			SessionID:       sessionID,
			WorkflowID:      run.WorkflowID,
			WorkflowVersion: run.WorkflowVersion,
			Input: map[string]any{
				"project_id":       sess.ProjectID,
				"project_dir":      sess.WorkspacePath,
				"workflow_run_id":  run.ID,
				"workflow_id":      run.WorkflowID,
				"workflow_version": run.WorkflowVersion,
				"blueprint_path":   run.BlueprintPath,
			},
		})
		// Release activeTopologyRuns before waking so a prompt advance into the
		// next bound phase can immediately start its pipeline.
		s.activeTopologyRuns.Delete(run.ID)
		if runErr != nil && runCtx.Err() == nil {
			slog.ErrorContext(runCtx, "topology settlement failed", "workflow_run_id", run.ID, "err", runErr)
			if s.Sessions != nil && s.Sessions.Coordinator != nil && s.Sessions.Coordinator.Runtime != nil {
				loop := s.Sessions.Coordinator.Runtime.CoordinatorLoop()
				if orchestration.IsAdvancePhaseError(runErr) {
					heldPhase := run.CurrentPhase
					stillRunning := true
					if current, getErr := s.Runs.Runs.Get(runCtx, run.ID); getErr == nil && current != nil {
						stillRunning = current.Status == wire.WorkflowRunStatusRunning
						if strings.TrimSpace(current.CurrentPhase) != "" {
							heldPhase = current.CurrentPhase
						}
					}
					if stillRunning {
						loop.Waits.BreakSleep(runCtx, sessionID, "topology_advance_failed", false)
						_ = loop.Nudges.Nudge(runCtx, sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{
							Vars: map[string]any{"advance_held_phase": heldPhase},
						})
						return
					}
				}
				loop.Waits.BreakSleep(runCtx, sessionID, "topology_settlement_failed", false)
			}
		}
	})
}

// RecoverOrchestratedTopologies restarts settlement for durable running runs.
func (s *Topology) RecoverOrchestratedTopologies(ctx context.Context) error {
	if s.Orchestrator == nil {
		return nil
	}
	runs, err := s.Runs.Runs.ListRunning(ctx)
	if err != nil {
		return fmt.Errorf("list running workflow topologies: %w", err)
	}
	for i := range runs {
		s.StartOrchestratedTopologyForRun(ctx, runs[i].SessionID, &runs[i])
	}
	return nil
}
