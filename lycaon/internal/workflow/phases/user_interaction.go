package phases

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// MarkTopologyStageComplete records stage output for topology gates.
func (m *Service) MarkTopologyStageComplete(ctx context.Context, runID, stage, output, designForkCriterion string) error {
	if m == nil {
		return fmt.Errorf("workflow manager not configured")
	}
	stage = strings.TrimSpace(stage)
	if stage == "" {
		return fmt.Errorf("empty topology stage")
	}
	if _, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		marked := runstate.MarkTopologyStage(vars, stage, output)
		if c := strings.TrimSpace(designForkCriterion); c != "" {
			marked = runstate.SetHostVar(marked, "options.criterion", c)
			marked = runstate.SetHostVar(marked, "artifact.selection.criterion", c)
		}
		return marked, !reflect.DeepEqual(vars, marked), nil
	}); err != nil {
		return err
	}
	return m.advanceAfterStage(ctx, runID, stage)
}

// advanceAfterStage moves the run on when a recorded stage was all its phase
// waited for. Recording a stage again changes nothing, so a step that stopped at
// a failed read may be asked for again as a whole. A refused step leaves the
// phase to the turn that settles it.
func (m *Service) advanceAfterStage(ctx context.Context, runID, stage string) error {
	_, err := m.TryAutoAdvance(ctx, runID)
	if err == nil {
		_, err = m.advanceTopologyBoundPhaseIfReady(ctx, runID, stage)
	}
	if toolrejection.AsToolReject(err) != nil {
		slog.InfoContext(ctx, "Finished stage left its phase open", "run_id", runID, "stage", stage, "error", err)
		return nil
	}
	return runstate.NotWritten(err)
}

// advanceTopologyBoundPhaseIfReady advances a satisfied topology phase.
func (m *Service) advanceTopologyBoundPhaseIfReady(ctx context.Context, runID, stage string) (*api.WorkflowRun, error) {
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.Status.IsTerminal() || run.Status == api.WorkflowRunStatusPaused {
		return run, nil
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, ok := manifest.PhaseByID(run.CurrentPhase)
	if !ok {
		return run, nil
	}
	bound := strings.TrimSpace(def.BindTopologyStage) == stage
	if !bound && len(def.BindParallelGroup) > 0 {
		for _, name := range def.BindParallelGroup {
			if strings.TrimSpace(name) == stage {
				bound = true
				break
			}
		}
	}
	if !bound {
		return run, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, runID)
	if err != nil {
		return nil, err
	}
	okGate, _, err := m.gateEvaluator().PhaseGateMet(ctx, manifest, run, vars)
	if err != nil || !okGate {
		return run, err
	}
	return m.Advance(ctx, runID)
}
