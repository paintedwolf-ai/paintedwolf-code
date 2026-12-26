package orchestration

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type restoredBatch struct {
	ID      string
	UnitIDs []string
	Missing []string
}

// ensureWorkflowBatch restores an existing workflow batch (creating any missing
// units) or creates a new batch when none exists.
func (o *OrchestratorImpl) ensureWorkflowBatch(
	ctx context.Context,
	existingBatchID string,
	batch TopologyBatch,
	keys []string,
	buildUnit func(key string) TopologyUnit,
	state *runState,
) (string, []string, error) {
	batchID := strings.TrimSpace(existingBatchID)
	if batchID == "" && batch.WorkflowRunID != "" {
		var err error
		batchID, _, err = o.workers.BatchByWorkflowRun(ctx, batch.WorkflowRunID)
		if err != nil {
			return "", nil, err
		}
	}
	if batchID != "" {
		restored, err := o.restoreBatch(ctx, batchID, keys, state)
		if err != nil {
			return "", nil, err
		}
		var missingUnits []TopologyUnit
		if len(restored.Missing) > 0 {
			if strings.TrimSpace(batch.ProjectID) == "" {
				return "", nil, fmt.Errorf("project_id required in RunRequest.Input")
			}
			missingUnits = make([]TopologyUnit, len(restored.Missing))
			for i, key := range restored.Missing {
				missingUnits[i] = buildUnit(key)
			}
		}
		batch.ID = batchID
		_, createdUnits, err := o.workers.CreateBatch(ctx, batch, missingUnits)
		if err != nil {
			return "", nil, err
		}
		if len(restored.Missing) > 0 {
			for i, key := range restored.Missing {
				state.stageUnits[key] = createdUnits[i].ID
			}
			restored.UnitIDs = make([]string, len(keys))
			for i, key := range keys {
				restored.UnitIDs[i] = state.stageUnits[key]
			}
		}
		return restored.ID, restored.UnitIDs, nil
	}
	units := make([]TopologyUnit, len(keys))
	for i, key := range keys {
		units[i] = buildUnit(key)
	}
	created, createdUnits, err := o.workers.CreateBatch(ctx, batch, units)
	if err != nil {
		return "", nil, err
	}
	unitIDs := make([]string, len(keys))
	for i, key := range keys {
		unitIDs[i] = createdUnits[i].ID
		state.stageUnits[key] = createdUnits[i].ID
	}
	return created.ID, unitIDs, nil
}

func (o *OrchestratorImpl) restoreBatch(ctx context.Context, id string, keys []string, state *runState) (*restoredBatch, error) {
	units, err := o.workers.ListUnits(ctx, id)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(keys))
	for _, key := range keys {
		allowed[key] = true
	}
	byKey := make(map[string]string, len(units))
	for _, u := range units {
		if !allowed[u.WorkID] {
			return nil, fmt.Errorf("stored topology batch has unexpected work key %q", u.WorkID)
		}
		if _, duplicate := byKey[u.WorkID]; duplicate {
			return nil, fmt.Errorf("stored topology batch repeats work key %q", u.WorkID)
		}
		byKey[u.WorkID] = u.ID
	}
	restored := &restoredBatch{ID: id, UnitIDs: make([]string, 0, len(keys))}
	for _, key := range keys {
		unitID, ok := byKey[key]
		if !ok {
			restored.Missing = append(restored.Missing, key)
			continue
		}
		restored.UnitIDs = append(restored.UnitIDs, unitID)
	}
	restoreRecordedUnits(state, units)
	return restored, nil
}

func (o *OrchestratorImpl) dispatchPendingUnit(
	ctx context.Context,
	batchID, unitID, workflowRunID string,
	isolated bool,
	binding *workspace.Binding,
) error {
	unit, err := o.workers.GetUnit(ctx, batchID, unitID)
	if err != nil {
		return err
	}
	if unit.Status != api.LegStatusPending {
		return nil
	}
	if isolated && (binding == nil || strings.TrimSpace(binding.ID) == "" || strings.TrimSpace(binding.Root) == "") {
		return fmt.Errorf("isolated topology unit %q missing workspace binding", unitID)
	}
	if err := o.assertWorkflowRunnable(ctx, workflowRunID); err != nil {
		return err
	}
	_, err = o.workers.DispatchUnit(ctx, batchID, unitID, binding)
	return err
}

func restoreRecordedUnits(state *runState, units []TopologyUnit) {
	clear(state.stageUnits)
	clear(state.completed)
	for _, u := range units {
		state.stageUnits[u.WorkID] = u.ID
		if u.Status != api.LegStatusComplete {
			continue
		}
		output := u.WorkID + " complete"
		if strings.TrimSpace(u.Summary) != "" {
			output = u.Summary
		}
		state.completed[u.WorkID] = true
		state.outputs[u.WorkID] = output
	}
}
