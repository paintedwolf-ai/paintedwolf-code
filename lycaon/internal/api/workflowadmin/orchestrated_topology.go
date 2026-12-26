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
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
	token := s.activeTopologySeq.Add(1)
	if _, active := s.activeTopologyRuns.LoadOrStore(run.ID, token); active {
		return
	}
	releaseMark := func() {
		s.activeTopologyRuns.CompareAndDelete(run.ID, token)
	}
	ctx, release := actionoutcome.Producer(ctx)
	s.background.Go(ctx, func(runCtx context.Context) {
		defer release()
		defer releaseMark()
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
		// Release only this goroutine's mark before waking or restarting so a
		// later pipeline's mark can never be removed by our deferred cleanup.
		releaseMark()
		if runErr != nil && runCtx.Err() == nil {
			if _, notRunnable := runstate.IsNotRunnable(runErr); notRunnable {
				if current, getErr := s.Runs.Runs.Get(runCtx, run.ID); getErr == nil && current != nil && current.Status == wire.WorkflowRunStatusRunning {
					s.StartOrchestratedTopologyForRun(runCtx, sessionID, current)
				}
				return
			}
			slog.ErrorContext(runCtx, "topology settlement failed", "workflow_run_id", run.ID, "err", runErr)
			if fromPhase, isAdvanceErr := orchestration.AdvancePhaseErrorFrom(runErr); isAdvanceErr {
				var heldRevision int64
				current, getErr := s.Runs.Runs.Get(runCtx, run.ID)
				if getErr == nil && current != nil {
					if current.Status != wire.WorkflowRunStatusRunning {
						s.breakTopologySleep(runCtx, sessionID, "topology_settlement_failed")
						return
					}
					if curPhase := strings.TrimSpace(current.CurrentPhase); curPhase != "" && fromPhase != "" && curPhase != fromPhase {
						// The advance committed before a post-commit hook failed; start the phase the run now stands in.
						s.StartOrchestratedTopologyForRun(runCtx, sessionID, current)
						return
					}
					if fromPhase == "" {
						fromPhase = strings.TrimSpace(current.CurrentPhase)
					}
					heldRevision = current.Revision
				}
				if s.Sessions != nil && s.Sessions.Coordinator != nil && s.Sessions.Coordinator.Runtime != nil {
					loop := s.Sessions.Coordinator.Runtime.CoordinatorLoop()
					loop.Waits.BreakSleep(runCtx, sessionID, "topology_advance_failed", false)
					vars := map[string]any{"advance_held": true}
					if fromPhase != "" {
						vars["advance_held_phase"] = fromPhase
					}
					_ = loop.Nudges.Nudge(runCtx, sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{
						AdvanceHeld: &anchor.PhaseEntryPrompt{
							RunID:    run.ID,
							PhaseID:  fromPhase,
							Revision: heldRevision,
						},
						Vars: vars,
					})
				}
				return
			}
			s.breakTopologySleep(runCtx, sessionID, "topology_settlement_failed")
		}
	})
}

func (s *Topology) breakTopologySleep(ctx context.Context, sessionID, reason string) {
	if s.Sessions == nil || s.Sessions.Coordinator == nil || s.Sessions.Coordinator.Runtime == nil {
		return
	}
	s.Sessions.Coordinator.Runtime.CoordinatorLoop().Waits.BreakSleep(ctx, sessionID, reason, false)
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
