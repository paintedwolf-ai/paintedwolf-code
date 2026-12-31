package orchestration

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// oneRun answers every question about its run alike.
type oneRun struct {
	status api.WorkflowRunStatus
	err    error
}

func (r oneRun) Get(_ context.Context, id string) (*api.WorkflowRun, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &api.WorkflowRun{ID: id, Status: r.status}, nil
}
func (r oneRun) AssertRunnable(context.Context, string) error { return r.err }

func orchestratorOf(workers TopologyWorkers, run oneRun) *OrchestratorImpl {
	return &OrchestratorImpl{workers: workers, workflows: &WorkflowRunLifecycle{Runs: run, Policy: run}}
}

// An answer that settles the run ends the wait; so does canceling the wait of a
// run whose store cannot be read.
func TestWaitsEndOnAnAnswerOrOnCancellation(t *testing.T) {
	workers := NewMemoryTopologyWorkers()
	batch, _, err := workers.CreateBatch(t.Context(), TopologyBatch{SessionID: "session"}, []TopologyUnit{{ID: "unit", WorkID: "work", Status: api.LegStatusPending}})
	testutil.FailErr(t, "create batch", err)
	o := orchestratorOf(workers, oneRun{status: api.WorkflowRunStatusRunning})
	for _, ids := range [][2]string{{batch.ID, "absent"}, {"absent", "unit"}} {
		if _, err := o.waitForUnit(t.Context(), "run", ids[0], ids[1]); !errors.Is(err, ErrTopologyUnitNotFound) {
			t.Errorf("wait for %v = %v", ids, err)
		}
	}
	state := &runState{workflowRunID: "run", stagePhases: map[string]map[string]bool{"stage": {"work": true}}}
	for _, answer := range []error{
		&runstate.NotRunnableError{RunID: "run", Status: api.WorkflowRunStatusPaused, Reason: "paused"},
		&runstate.NotRunnableError{RunID: "run", Status: api.WorkflowRunStatusCanceled, Reason: "canceled"},
		&runstate.WorkflowVersionUnavailableError{WorkflowID: "workflow", Version: "1.0.0"},
		fmt.Errorf("get run: %w", runstate.ErrNotFound),
	} {
		if err := orchestratorOf(workers, oneRun{err: answer}).waitForWorkflowStagePhase(t.Context(), state, "stage"); !errors.Is(err, answer) {
			t.Errorf("run that is settled by %v = %v", answer, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- orchestratorOf(workers, oneRun{err: errUnreadable}).waitForWorkflowStagePhase(ctx, state, "stage")
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled wait = %v", err)
	}
}

// unreadableUnits fails its reads. A wait that goes on after the first is told
// that the worker is gone, so it ends with another answer.
type unreadableUnits struct {
	*MemoryTopologyWorkers
	asked int
}

func (u *unreadableUnits) GetUnit(context.Context, string, string) (*TopologyUnit, error) {
	if u.asked++; u.asked > 1 {
		return nil, ErrTopologyUnitNotFound
	}
	return nil, errUnreadable
}

func TestARunThatEndedEndsAWaitForUnreadableWorkers(t *testing.T) {
	canceled := orchestratorOf(&unreadableUnits{}, oneRun{status: api.WorkflowRunStatusCanceled})
	if _, err := canceled.settleUnits(t.Context(), "run", "batch", []string{"unit"}); !runstate.EndsRun(err) {
		t.Errorf("wait of a canceled run = %v", err)
	}
	deleted := orchestratorOf(&unreadableUnits{}, oneRun{err: runstate.ErrNotFound})
	if _, err := deleted.waitForUnit(t.Context(), "run", "batch", "unit"); !errors.Is(err, runstate.ErrNotFound) {
		t.Errorf("wait of a deleted run = %v", err)
	}
	paused := orchestratorOf(&unreadableUnits{}, oneRun{status: api.WorkflowRunStatusPaused})
	if _, err := paused.waitForUnit(t.Context(), "run", "batch", "unit"); !errors.Is(err, ErrTopologyUnitNotFound) {
		t.Errorf("wait of a paused run = %v", err)
	}
}

// unsureDispatch cannot tell whether its worker went out the first time.
type unsureDispatch struct {
	*MemoryTopologyWorkers
	asked int
}

func (d *unsureDispatch) DispatchUnit(context.Context, string, string) (*TopologyUnit, error) {
	if d.asked++; d.asked > 1 {
		return nil, nil
	}
	return nil, errUnreadable
}

func TestADispatchOfUnknownResultIsNotRepeated(t *testing.T) {
	workers := &unsureDispatch{}
	o := orchestratorOf(workers, oneRun{status: api.WorkflowRunStatusRunning})
	if err := o.dispatchUnit(t.Context(), "run", "batch", "unit"); !errors.Is(err, errUnreadable) || workers.asked != 1 {
		t.Fatalf("dispatch = %v after %d requests", err, workers.asked)
	}
}
