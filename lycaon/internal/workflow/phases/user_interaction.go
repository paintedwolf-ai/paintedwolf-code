package phases

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordTopologyStages records all completed stage outputs of a wave in one
// write without advancing the run. A run that has ended takes no result.
func (m *Service) RecordTopologyStages(ctx context.Context, runID string, outputs map[string]string, designForkCriterion string) error {
	if m == nil {
		return fmt.Errorf("workflow manager not configured")
	}
	if len(outputs) == 0 {
		return fmt.Errorf("empty topology stage")
	}
	stages := make([]string, 0, len(outputs))
	trimmed := make(map[string]string, len(outputs))
	for rawStage, output := range outputs {
		stage := strings.TrimSpace(rawStage)
		if stage == "" {
			return fmt.Errorf("empty topology stage")
		}
		stages = append(stages, stage)
		trimmed[stage] = output
	}
	slices.Sort(stages)
	run, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if err := runstate.RefuseEnded(run); err != nil {
			return nil, false, err
		}
		for _, stage := range stages {
			vars = runstate.MarkTopologyStage(vars, stage, trimmed[stage])
		}
		if c := strings.TrimSpace(designForkCriterion); c != "" {
			vars = runstate.SetHostVar(vars, "options.criterion", c)
			vars = runstate.SetHostVar(vars, "artifact.selection.criterion", c)
		}
		return vars, true, nil
	})
	if err != nil {
		return err
	}
	if run == nil {
		return runstate.ErrNotFound
	}
	return nil
}

// MarkTopologyStageComplete records one stage output and attempts one advance.
func (m *Service) MarkTopologyStageComplete(ctx context.Context, runID, stage, output, designForkCriterion string) error {
	if err := m.RecordTopologyStages(ctx, runID, map[string]string{stage: output}, designForkCriterion); err != nil {
		return err
	}
	_, err := m.TryAutoAdvance(ctx, runID)
	return err
}
