package workflow

import (
	"context"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordBoardOrientReady stamps the board orientation gate.
func (m *Fanout) RecordBoardOrientReady(ctx context.Context, sessionID, injectKey string) error {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || active == nil {
		return err
	}
	stamped := false
	if _, err := m.Vars.Stamp(ctx, active.ID, func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		stamped = false
		manifest, err := m.Resolver.ForRun(ctx, run)
		if err != nil {
			return nil, false, err
		}
		def, err := manifest.CurrentPhase(run)
		if err != nil {
			return nil, false, err
		}
		if !workflowdef.PhaseHasGate(def, "recon_or_board_ready") {
			return nil, false, nil
		}
		stamped = true
		return SetBoardOrientReadyVar(vars, injectKey), true, nil
	}); err != nil {
		return err
	}
	if !stamped {
		return nil
	}
	_, err = m.Phases.TryAutoAdvance(ctx, active.ID)
	return err
}

// RecordWorkerTerminalProof evaluates worker-cycle gates after completion.
func (m *Fanout) RecordWorkerTerminalProof(ctx context.Context, sessionID, completingJobID, summaryStatus string) error {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || active == nil {
		return err
	}
	if m.WorkerTasks != nil {
		tasks, err := m.WorkerTasks(ctx, active.ID)
		if err != nil {
			return err
		}
		matched := false
		for _, task := range tasks {
			if task.ID == completingJobID && task.ParentSessionID == sessionID && task.WorkflowRunID == active.ID && task.WorkflowPhase == active.CurrentPhase && task.Status.IsTerminal() {
				matched = true
				break
			}
		}
		if !matched {
			return nil
		}
	}
	return m.recordWorkerTerminalProof(ctx, active, completingJobID, summaryStatus)
}

func (m *Fanout) recordWorkerTerminalProof(ctx context.Context, active *api.WorkflowRun, completingJobID, summaryStatus string) error {
	sessionID := active.SessionID
	lock := m.settlement.Acquire(sessionID)
	lock.Lock()
	defer lock.Unlock()
	status := strings.TrimSpace(summaryStatus)
	mutated := false
	clearWorkerCycle := false
	if _, err := m.Vars.Stamp(ctx, active.ID, func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		mutated = false
		clearWorkerCycle = false
		manifest, err := m.Resolver.ForRun(ctx, run)
		if err != nil {
			return nil, false, err
		}
		def, err := manifest.CurrentPhase(run)
		if err != nil {
			return nil, false, err
		}
		if run.ID != active.ID || run.CurrentPhase != active.CurrentPhase || run.Status != api.WorkflowRunStatusRunning {
			return nil, false, nil
		}
		baseDef, _ := manifest.PhaseByID(run.CurrentPhase)
		if workflowdef.PhaseHasGate(def, "worker_cycle_ready") || workflowdef.PhaseHasGate(baseDef, "worker_cycle_ready") {
			vars, err = m.stampFanoutCoverage(ctx, run, vars)
			if err != nil {
				return nil, false, err
			}
			vars = SetWorkerCycleEvalVars(vars, completingJobID, status)
			vars = workflowreview.StampFanoutExecuteOutput(ctx, m.TranscriptStore, sessionID, vars)
			mutated = true
			clearWorkerCycle = true
		}
		if workflowdef.PhaseHasGate(def, "recon_or_board_ready") && api.WorkerSummaryStatus(status).IsSucceeded() {
			vars = SetBoardOrientReadyVar(vars, completingJobID)
			mutated = true
		}
		return vars, mutated, nil
	}); err != nil {
		return err
	}
	if !mutated {
		return nil
	}
	advanced, err := m.Phases.TryAutoAdvance(ctx, active.ID)
	if err != nil {
		return err
	}
	if clearWorkerCycle {
		if _, err := m.Vars.Stamp(ctx, active.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
			return ClearWorkerCycleEvalVars(vars), true, nil
		}); err != nil {
			return err
		}
	}
	if workflowdef.RunHasParent(advanced) {
		_, err = m.Phases.TryAutoAdvanceThroughCommittedGates(ctx, advanced.ID, 2)
		return err
	}
	return nil
}
