package workflowadmin

import (
	"context"
	"errors"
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
	s.activeMu.Lock()
	if s.activeRuns == nil {
		s.activeRuns = make(map[string]*activeTopologyRun)
	}
	if existing := s.activeRuns[run.ID]; existing != nil {
		existing.restart = true
		existing.sessionID = sessionID
		existing.run = *run
		existing.projectID = sess.ProjectID
		existing.projectDir = sess.WorkspacePath
		s.activeMu.Unlock()
		return
	}
	entry := &activeTopologyRun{
		sessionID:  sessionID,
		run:        *run,
		projectID:  sess.ProjectID,
		projectDir: sess.WorkspacePath,
	}
	s.activeRuns[run.ID] = entry
	s.activeMu.Unlock()

	released := false
	releaseMarkNow := func() {
		s.activeMu.Lock()
		defer s.activeMu.Unlock()
		if released {
			return
		}
		released = true
		if s.activeRuns[run.ID] == entry {
			delete(s.activeRuns, run.ID)
		}
	}
	takeRestartOrRelease := func() (bool, string, wire.WorkflowRun, string, string) {
		s.activeMu.Lock()
		defer s.activeMu.Unlock()
		if released {
			return false, "", wire.WorkflowRun{}, "", ""
		}
		if entry.restart {
			entry.restart = false
			return true, entry.sessionID, entry.run, entry.projectID, entry.projectDir
		}
		released = true
		if s.activeRuns[run.ID] == entry {
			delete(s.activeRuns, run.ID)
		}
		return false, "", wire.WorkflowRun{}, "", ""
	}
	ctx, release := actionoutcome.Producer(ctx)
	s.background.Go(ctx, func(runCtx context.Context) {
		defer release()
		defer releaseMarkNow()
		curSessionID := sessionID
		curRun := *run
		curProjectID := sess.ProjectID
		curProjectDir := sess.WorkspacePath
		for {
			_, runErr := s.Orchestrator.Run(runCtx, orchestration.RunRequest{
				SessionID:       curSessionID,
				WorkflowID:      curRun.WorkflowID,
				WorkflowVersion: curRun.WorkflowVersion,
				Input: map[string]any{
					"project_id":       curProjectID,
					"project_dir":      curProjectDir,
					"workflow_run_id":  curRun.ID,
					"workflow_id":      curRun.WorkflowID,
					"workflow_version": curRun.WorkflowVersion,
					"blueprint_path":   curRun.BlueprintPath,
				},
			})
			if runCtx.Err() != nil {
				releaseMarkNow()
				return
			}
			// Handle this round's outcome first, as if nothing had been remembered.
			var heldAdvance *anchor.PhaseEntryPrompt
			var heldFromPhase string
			if runErr != nil && !errors.Is(runErr, orchestration.ErrTopologyUnitNotFound) {
				if _, notRunnable := runstate.IsNotRunnable(runErr); !notRunnable {
					slog.ErrorContext(runCtx, "topology settlement failed", "workflow_run_id", curRun.ID, "err", runErr)
					if fromPhase, heldRevision, isAdvanceErr := orchestration.AdvancePhaseErrorDetails(runErr); isAdvanceErr {
						current, getErr := s.Runs.Runs.Get(runCtx, curRun.ID)
						if getErr == nil && current != nil {
							if current.Status != wire.WorkflowRunStatusRunning {
								releaseMarkNow()
								s.breakTopologySleep(runCtx, curSessionID, "topology_settlement_failed")
								return
							}
							if curPhase := strings.TrimSpace(current.CurrentPhase); curPhase != "" && fromPhase != "" && curPhase != fromPhase {
								// The advance committed before a post-commit hook failed; continue if the new phase is bound.
								if manifest.BoundPhases[curPhase] {
									s.activeMu.Lock()
									if !entry.restart {
										entry.restart = true
										entry.sessionID = curSessionID
										entry.run = *current
										entry.projectID = curProjectID
										entry.projectDir = curProjectDir
									}
									s.activeMu.Unlock()
								}
							} else {
								heldFromPhase = fromPhase
								if strings.TrimSpace(curRun.ID) != "" && fromPhase != "" && heldRevision > 0 {
									heldAdvance = &anchor.PhaseEntryPrompt{
										RunID:    curRun.ID,
										PhaseID:  fromPhase,
										Revision: heldRevision,
									}
								}
							}
						} else {
							heldFromPhase = fromPhase
							if strings.TrimSpace(curRun.ID) != "" && fromPhase != "" && heldRevision > 0 {
								heldAdvance = &anchor.PhaseEntryPrompt{
									RunID:    curRun.ID,
									PhaseID:  fromPhase,
									Revision: heldRevision,
								}
							}
						}
					} else {
						// Failed for good: log, release mark, wake chat, done.
						releaseMarkNow()
						s.breakTopologySleep(runCtx, curSessionID, "topology_settlement_failed")
						return
					}
				}
			}
			// Take a remembered start under the same lock, or release the mark if none is remembered.
			shouldRestart, nextSessionID, nextRun, nextProjectID, nextProjectDir := takeRestartOrRelease()
			if shouldRestart {
				curSessionID, curRun, curProjectID, curProjectDir = nextSessionID, nextRun, nextProjectID, nextProjectDir
				continue
			}
			// Only the last round notifies the chat about a held advance.
			if heldAdvance != nil || heldFromPhase != "" {
				s.notifyHeldTopologyAdvance(runCtx, curSessionID, heldAdvance, heldFromPhase)
			}
			return
		}
	})
}

func (s *Topology) notifyHeldTopologyAdvance(ctx context.Context, sessionID string, heldAdvance *anchor.PhaseEntryPrompt, heldFromPhase string) {
	if s.Sessions == nil || s.Sessions.Coordinator == nil || s.Sessions.Coordinator.Runtime == nil {
		return
	}
	loop := s.Sessions.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.BreakSleep(ctx, sessionID, "topology_advance_failed", false)
	if heldAdvance != nil {
		_ = loop.Nudges.Nudge(ctx, sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{
			AdvanceHeld: heldAdvance,
			Vars: map[string]any{
				"advance_held":       true,
				"advance_held_phase": heldFromPhase,
			},
		})
	}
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
