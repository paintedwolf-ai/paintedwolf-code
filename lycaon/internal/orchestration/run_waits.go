package orchestration

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

const (
	unitLookInterval  = 25 * time.Millisecond
	phaseLookInterval = 100 * time.Millisecond
)

// ErrTopologyUnitNotFound reports a batch or unit the topology does not have.
var ErrTopologyUnitNotFound = errors.New("topology unit not found")

// ErrTopologyChangeRefused reports a change of a unit that asking again cannot
// make.
var ErrTopologyChangeRefused = errors.New("topology change refused")

// awaitAnswer looks at the store until look reports that its answer is in. A
// failed read is no answer, so the wait goes on; it ends when what it waits
// for is gone or the run cannot continue (including a pause). While reads
// fail, the run says that it waits for fact.
func (o *OrchestratorImpl) awaitAnswer(ctx context.Context, workflowRunID, name string, fact runstate.UnreadFact, interval time.Duration, look func() (bool, error)) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	poll := workcount.StartPoll(ctx, "orchestration."+name, interval)
	defer poll.Stop()
	wait := o.newUnreadWait(workflowRunID, name, fact)
	defer wait.over(ctx)
	for {
		answered, err := look()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, notRunnable := runstate.IsNotRunnable(err); notRunnable || errors.Is(err, ErrTopologyUnitNotFound) || runstate.EndsRun(err) {
			return err
		}
		if err == nil && answered {
			return nil
		}
		if err != nil {
			if ended := o.runEnded(ctx, workflowRunID); ended != nil {
				return ended
			}
			wait.goesOn(ctx, err)
		} else {
			wait.over(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			poll.Wake()
		}
	}
}

// runEnded returns the answer that a run is over. Its workers may stay
// unreadable after it was canceled.
func (o *OrchestratorImpl) runEnded(ctx context.Context, workflowRunID string) error {
	if o.workflows == nil || strings.TrimSpace(workflowRunID) == "" {
		return nil
	}
	run, err := o.workflows.Runs.Get(ctx, workflowRunID)
	if err == nil && run.Status.IsTerminal() {
		return &runstate.NotRunnableError{RunID: run.ID, Status: run.Status, Reason: string(run.Status)}
	}
	if runstate.EndsRun(err) {
		return err
	}
	return nil
}

// awaitWrite makes a change of the run once its reads work. It is asked for
// again only while nothing was stored; any other result is final, because the
// change may have been made.
func (o *OrchestratorImpl) awaitWrite(ctx context.Context, workflowRunID, name string, write func() error) error {
	var result error
	err := o.awaitAnswer(ctx, workflowRunID, name, runstate.UnreadRun, unitLookInterval, func() (bool, error) {
		result = write()
		var notWritten *runstate.NotWrittenError
		if errors.As(result, &notWritten) {
			return false, result
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	return result
}

func (o *OrchestratorImpl) dispatchUnit(ctx context.Context, workflowRunID, batchID, unitID string) error {
	return o.awaitWrite(ctx, workflowRunID, "dispatchUnit", func() error {
		_, err := o.workers.DispatchUnit(ctx, batchID, unitID)
		return err
	})
}

// updateUnit changes a planned unit. One identity covers every request of this
// change, so asking again is harmless even after a write of unknown result.
func (o *OrchestratorImpl) updateUnit(ctx context.Context, workflowRunID, batchID string, unit TopologyUnit) error {
	operationID := uuid.NewString()
	var refused error
	err := o.awaitAnswer(ctx, workflowRunID, "updateUnit", runstate.UnreadWorkers, unitLookInterval, func() (bool, error) {
		err := o.workers.UpdateUnit(ctx, operationID, batchID, unit)
		if errors.Is(err, ErrTopologyChangeRefused) {
			refused = err
			return true, nil
		}
		return true, err
	})
	if err != nil {
		return err
	}
	return refused
}

func (o *OrchestratorImpl) recordTopologyStages(ctx context.Context, workflowRunID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error {
	if o == nil || o.workflows == nil || strings.TrimSpace(workflowRunID) == "" {
		return nil
	}
	return o.awaitWrite(ctx, workflowRunID, "recordTopologyStages", func() error {
		return o.workflows.Topology.RecordTopologyStages(ctx, workflowRunID, outputs, workerIDs, designForkCriterion)
	})
}

func (o *OrchestratorImpl) readUnit(ctx context.Context, workflowRunID, batchID, unitID string) (*TopologyUnit, error) {
	return o.awaitUnit(ctx, workflowRunID, "readUnit", batchID, unitID, func(*TopologyUnit) bool { return true })
}

func (o *OrchestratorImpl) waitForUnit(ctx context.Context, workflowRunID, batchID, unitID string) (*TopologyUnit, error) {
	return o.awaitUnit(ctx, workflowRunID, "waitForUnit", batchID, unitID, func(unit *TopologyUnit) bool { return unit.Status.IsTerminal() })
}

func (o *OrchestratorImpl) awaitUnit(ctx context.Context, workflowRunID, name, batchID, unitID string, reached func(*TopologyUnit) bool) (*TopologyUnit, error) {
	var unit *TopologyUnit
	err := o.awaitAnswer(ctx, workflowRunID, name, runstate.UnreadWorkers, unitLookInterval, func() (bool, error) {
		var err error
		unit, err = o.workers.GetUnit(ctx, batchID, unitID)
		return err == nil && reached(unit), err
	})
	if err != nil {
		return nil, err
	}
	return unit, nil
}

func (o *OrchestratorImpl) settleUnits(ctx context.Context, workflowRunID, batchID string, unitIDs []string) ([]*TopologyUnit, error) {
	settled := make([]*TopologyUnit, len(unitIDs))
	err := o.awaitAnswer(ctx, workflowRunID, "settleUnits", runstate.UnreadWorkers, unitLookInterval, func() (bool, error) {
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
	err = o.awaitAnswer(ctx, workflowRunID, "batchByWorkflowRun", runstate.UnreadWorkers, unitLookInterval, func() (bool, error) {
		id, found, err = o.workers.BatchByWorkflowRun(ctx, workflowRunID)
		return true, err
	})
	return id, found, err
}

func (o *OrchestratorImpl) listUnits(ctx context.Context, workflowRunID, batchID string) (units []TopologyUnit, err error) {
	err = o.awaitAnswer(ctx, workflowRunID, "listUnits", runstate.UnreadWorkers, unitLookInterval, func() (bool, error) {
		units, err = o.workers.ListUnits(ctx, batchID)
		return true, err
	})
	return units, err
}

func (o *OrchestratorImpl) assertWorkflowRunnable(ctx context.Context, workflowRunID string) error {
	if o == nil || o.workflows == nil || strings.TrimSpace(workflowRunID) == "" {
		return nil
	}
	return o.awaitAnswer(ctx, workflowRunID, "assertWorkflowRunnable", runstate.UnreadRun, unitLookInterval, func() (bool, error) {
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
	return o.awaitAnswer(ctx, state.workflowRunID, "waitForWorkflowStagePhase", runstate.UnreadRun, phaseLookInterval, func() (bool, error) {
		if err := o.workflows.Policy.AssertRunnable(ctx, state.workflowRunID); err != nil {
			return false, err
		}
		run, err := o.workflows.Runs.Get(ctx, state.workflowRunID)
		if err != nil {
			return false, err
		}
		phase := strings.TrimSpace(run.CurrentPhase)
		o.mu.Lock()
		state.phase = phase
		o.mu.Unlock()
		return allowed[phase], nil
	})
}
