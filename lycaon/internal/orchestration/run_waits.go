package orchestration

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

const (
	unitLookInterval  = 25 * time.Millisecond
	phaseLookInterval = 100 * time.Millisecond
)

// ErrTopologyUnitNotFound reports a batch or unit the topology does not have.
var ErrTopologyUnitNotFound = errors.New("topology unit not found")

// settlesRun reports an answer that ends the run, as opposed to a read that
// failed and says nothing about it.
func settlesRun(err error) bool {
	var notRunnable *runstate.NotRunnableError
	var unavailable *runstate.WorkflowVersionUnavailableError
	return errors.Is(err, ErrTopologyUnitNotFound) || errors.Is(err, runstate.ErrNotFound) ||
		errors.As(err, &notRunnable) || errors.As(err, &unavailable)
}

// awaitAnswer looks at the store until look reports that its answer is in. A
// failed read is no answer: the run stays open and the next look decides.
func awaitAnswer(ctx context.Context, name string, interval time.Duration, look func() (bool, error)) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	poll := workcount.StartPoll(ctx, "orchestration."+name, interval)
	defer poll.Stop()
	unread := false
	for {
		answered, err := look()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && settlesRun(err) {
			return err
		}
		if (err != nil) != unread {
			unread = err != nil
			if unread {
				slog.WarnContext(ctx, "Topology run cannot be read; it stays open until it can", "wait", name, "error", err)
			} else {
				slog.InfoContext(ctx, "Topology run can be read again", "wait", name)
			}
		}
		if err == nil && answered {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			poll.Wake()
		}
	}
}

func (o *OrchestratorImpl) readUnit(ctx context.Context, batchID, unitID string) (*TopologyUnit, error) {
	return o.awaitUnit(ctx, "readUnit", batchID, unitID, func(*TopologyUnit) bool { return true })
}

func (o *OrchestratorImpl) waitForUnit(ctx context.Context, batchID, unitID string) (*TopologyUnit, error) {
	return o.awaitUnit(ctx, "waitForUnit", batchID, unitID, func(unit *TopologyUnit) bool { return unit.Status.IsTerminal() })
}

func (o *OrchestratorImpl) awaitUnit(ctx context.Context, name, batchID, unitID string, reached func(*TopologyUnit) bool) (*TopologyUnit, error) {
	var unit *TopologyUnit
	err := awaitAnswer(ctx, name, unitLookInterval, func() (bool, error) {
		var err error
		unit, err = o.workers.GetUnit(ctx, batchID, unitID)
		return err == nil && reached(unit), err
	})
	if err != nil {
		return nil, err
	}
	return unit, nil
}

func (o *OrchestratorImpl) settleUnits(ctx context.Context, batchID string, unitIDs []string) ([]*TopologyUnit, error) {
	settled := make([]*TopologyUnit, len(unitIDs))
	err := awaitAnswer(ctx, "settleUnits", unitLookInterval, func() (bool, error) {
		open := 0
		for i, unitID := range unitIDs {
			if settled[i] != nil {
				continue
			}
			unit, err := o.workers.GetUnit(ctx, batchID, unitID)
			if err != nil {
				return false, err
			}
			if unit.Status.IsTerminal() {
				settled[i] = unit
				continue
			}
			open++
		}
		return open == 0, nil
	})
	if err != nil {
		return nil, err
	}
	return settled, nil
}

// batchByWorkflowRun finds the batch a run already has; an unread answer would
// otherwise plan the run's workers a second time or end it.
func (o *OrchestratorImpl) batchByWorkflowRun(ctx context.Context, workflowRunID string) (id string, found bool, err error) {
	err = awaitAnswer(ctx, "batchByWorkflowRun", unitLookInterval, func() (bool, error) {
		id, found, err = o.workers.BatchByWorkflowRun(ctx, workflowRunID)
		return true, err
	})
	return id, found, err
}

func (o *OrchestratorImpl) listUnits(ctx context.Context, batchID string) (units []TopologyUnit, err error) {
	err = awaitAnswer(ctx, "listUnits", unitLookInterval, func() (bool, error) {
		units, err = o.workers.ListUnits(ctx, batchID)
		return true, err
	})
	return units, err
}

func (o *OrchestratorImpl) assertWorkflowRunnable(ctx context.Context, workflowRunID string) error {
	if o.workflows == nil || strings.TrimSpace(workflowRunID) == "" {
		return nil
	}
	return awaitAnswer(ctx, "assertWorkflowRunnable", unitLookInterval, func() (bool, error) {
		return true, o.workflows.Policy.AssertRunnable(ctx, workflowRunID)
	})
}

func (o *OrchestratorImpl) waitForWorkflowStagePhase(ctx context.Context, state *runState, stage string) error {
	if o == nil || o.workflows == nil || state == nil || strings.TrimSpace(state.workflowRunID) == "" {
		return nil
	}
	allowed := state.stagePhases[strings.TrimSpace(stage)]
	if len(allowed) == 0 {
		return nil
	}
	return awaitAnswer(ctx, "waitForWorkflowStagePhase", phaseLookInterval, func() (bool, error) {
		if err := o.workflows.Policy.AssertRunnable(ctx, state.workflowRunID); err != nil {
			return false, err
		}
		run, err := o.workflows.Runs.Get(ctx, state.workflowRunID)
		if err != nil {
			return false, err
		}
		phase := strings.TrimSpace(run.CurrentPhase)
		o.mu.Lock()
		if !state.cancelRequested {
			state.phase = phase
		}
		o.mu.Unlock()
		return allowed[phase], nil
	})
}
