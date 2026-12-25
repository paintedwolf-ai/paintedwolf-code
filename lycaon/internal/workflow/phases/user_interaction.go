package phases

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"strings"
)

// MarkTopologyStageComplete records stage output for topology gates. A run that
// has ended takes no result: the answer that counts is the one the write is
// made against, which a cancel in between turns into a conflict.
func (m *Service) MarkTopologyStageComplete(ctx context.Context, runID, stage, output, designForkCriterion string) error {
	if m == nil {
		return fmt.Errorf("workflow manager not configured")
	}
	stage = strings.TrimSpace(stage)
	if stage == "" {
		return fmt.Errorf("empty topology stage")
	}
	run, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if err := runstate.RefuseEnded(run); err != nil {
			return nil, false, err
		}
		vars = runstate.MarkTopologyStage(vars, stage, output)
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
	_, _ = m.tryAutoAdvance(ctx, runID, stage)
	return nil
}
