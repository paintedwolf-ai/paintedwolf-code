package phases

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// RecordTopologyStages records all completed stage outputs of a wave in one
// write without advancing the run. Every stage must name the worker(s) its
// result came from; a run that has ended takes no result, and any stage with a
// closed or superseded worker is ignored.
func (m *Service) RecordTopologyStages(ctx context.Context, runID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error {
	if m == nil {
		return fmt.Errorf("workflow manager not configured")
	}
	if len(outputs) == 0 {
		return fmt.Errorf("empty topology stage")
	}
	trimmed := make(map[string]string, len(outputs))
	trimmedWorkers := make(map[string][]string, len(outputs))
	for rawStage, output := range outputs {
		stage := strings.TrimSpace(rawStage)
		if stage == "" {
			return fmt.Errorf("empty topology stage")
		}
		trimmed[stage] = output
		var ids []string
		for _, rawID := range workerIDs[rawStage] {
			if wid := strings.TrimSpace(rawID); wid != "" {
				ids = append(ids, wid)
			}
		}
		if len(ids) == 0 {
			return fmt.Errorf("topology stage %q requires worker IDs", stage)
		}
		trimmedWorkers[stage] = ids
	}
	run, err := m.Vars.StampTopologyStages(ctx, runID, trimmed, trimmedWorkers, designForkCriterion)
	if err != nil {
		return err
	}
	if run == nil {
		return runstate.ErrNotFound
	}
	return nil
}
