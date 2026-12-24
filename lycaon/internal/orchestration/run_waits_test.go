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

type fixedPolicy struct{ err error }

func (p fixedPolicy) AssertRunnable(context.Context, string) error { return p.err }

// An answer that settles the run ends the wait; so does canceling a run whose
// store cannot be read.
func TestWaitsEndOnAnAnswerOrOnCancellation(t *testing.T) {
	workers := NewMemoryTopologyWorkers()
	batch, _, err := workers.CreateBatch(t.Context(), TopologyBatch{SessionID: "session"}, []TopologyUnit{{ID: "unit", WorkID: "work", Status: api.LegStatusPending}})
	testutil.FailErr(t, "create batch", err)
	o := &OrchestratorImpl{workers: workers}
	for _, ids := range [][2]string{{batch.ID, "absent"}, {"absent", "unit"}} {
		if _, err := o.waitForUnit(t.Context(), ids[0], ids[1]); !errors.Is(err, ErrTopologyUnitNotFound) {
			t.Errorf("wait for %v = %v", ids, err)
		}
	}
	for _, answer := range []error{
		&runstate.NotRunnableError{RunID: "run", Status: api.WorkflowRunStatusCanceled, Reason: "canceled"},
		&runstate.WorkflowVersionUnavailableError{WorkflowID: "workflow", Version: "1.0.0"},
		fmt.Errorf("get run: %w", runstate.ErrNotFound),
	} {
		o.workflows = &WorkflowRunLifecycle{Policy: fixedPolicy{answer}, EndsRun: runstate.EndsRun}
		if err := o.assertWorkflowRunnable(t.Context(), "run"); !errors.Is(err, answer) {
			t.Errorf("run that is settled by %v = %v", answer, err)
		}
	}
	o.workflows = &WorkflowRunLifecycle{Policy: fixedPolicy{errors.New("store cannot be read")}, EndsRun: runstate.EndsRun}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- o.assertWorkflowRunnable(ctx, "run") }()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled wait = %v", err)
	}
}
