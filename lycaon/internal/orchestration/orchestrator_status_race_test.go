package orchestration

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type statusWorkflowRunsStub struct {
	run *api.WorkflowRun
}

func (s *statusWorkflowRunsStub) Get(_ context.Context, _ string) (*api.WorkflowRun, error) {
	cp := *s.run
	return &cp, nil
}

func (s *statusWorkflowRunsStub) ActiveBySession(_ context.Context, _ string) (*api.WorkflowRun, error) {
	return s.Get(context.Background(), "")
}

func TestOrchestratorStatusClearsActiveWhenWorkflowCanceled(t *testing.T) {
	runs := &statusWorkflowRunsStub{
		run: &api.WorkflowRun{
			ID:           "wf-run-1",
			Status:       api.WorkflowRunStatusRunning,
			CurrentPhase: "hunt",
		},
	}
	orch := NewOrchestratorImpl(OrchestratorDeps{
		Workflows: &WorkflowRunLifecycle{Runs: runs},
	})
	orch.registerRun("topo-run-1", &runState{
		runID:         "topo-run-1",
		workflowRunID: "wf-run-1",
		phase:         "hunt",
		active:        true,
	})

	before, err := orch.Status(t.Context(), "topo-run-1")
	testutil.FailErr(t, "read active topology status", err)
	if !before.Active || before.Phase != "hunt" {
		t.Fatalf("active status = %+v, want Active=true Phase=hunt", before)
	}

	runs.run.Status = api.WorkflowRunStatusCanceled
	after, err := orch.Status(t.Context(), "topo-run-1")
	testutil.FailErr(t, "read canceled topology status", err)
	if after.Active || after.Phase != string(api.WorkflowRunStatusCanceled) {
		t.Fatalf("canceled status = %+v, want Active=false Phase=canceled", after)
	}
}

// TestOrchestratorRegisterRunPrunesOldCompletedRuns guards the retention
// policy for OrchestratorImpl.runs: entries must stay queryable for a bounded
// window after completion (callers poll Status once immediately after the
// synchronous Run call returns), but must not accumulate forever.
func TestOrchestratorRegisterRunPrunesOldCompletedRuns(t *testing.T) {
	orch := NewOrchestratorImpl(OrchestratorDeps{})

	orch.registerRun("old-done", &runState{
		runID: "old-done", active: false,
		completedAt: time.Now().Add(-runRetentionWindow - time.Minute),
	})
	orch.registerRun("recent-done", &runState{
		runID: "recent-done", active: false,
		completedAt: time.Now().Add(-time.Second),
	})
	orch.registerRun("still-active", &runState{runID: "still-active", active: true})

	// Registering a new run opportunistically sweeps runs completed more than
	// runRetentionWindow ago.
	orch.registerRun("new-run", &runState{runID: "new-run", active: true})

	orch.mu.RLock()
	_, oldPresent := orch.runs["old-done"]
	_, recentPresent := orch.runs["recent-done"]
	_, activePresent := orch.runs["still-active"]
	_, newPresent := orch.runs["new-run"]
	orch.mu.RUnlock()

	if oldPresent {
		t.Error("run completed well past the retention window should have been pruned")
	}
	if !recentPresent {
		t.Error("recently completed run should still be queryable via Status")
	}
	if !activePresent {
		t.Error("an active run must never be pruned")
	}
	if !newPresent {
		t.Error("newly registered run should be present")
	}
}
