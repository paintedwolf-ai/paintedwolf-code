package orchestration

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/pkg/api"
)

type captureFailControls struct {
	mu      sync.Mutex
	failed  bool
	failure api.WorkflowFailure
}

func (c *captureFailControls) Cancel(context.Context, string, string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{Status: api.WorkflowRunStatusCanceled}, nil
}

func (c *captureFailControls) Fail(_ context.Context, runID string, failure api.WorkflowFailure) (*api.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed = true
	c.failure = failure
	return &api.WorkflowRun{ID: runID, Status: api.WorkflowRunStatusFailed, Failure: &failure}, nil
}

type noopRunPolicy struct{}

func (noopRunPolicy) AssertRunnable(context.Context, string) error { return nil }

type staticRunReader struct{ phase string }

func (r staticRunReader) Get(_ context.Context, runID string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{ID: runID, Status: api.WorkflowRunStatusRunning, CurrentPhase: r.phase}, nil
}

type recordingDispatchWorkers struct {
	*MemoryTopologyWorkers
	mu         sync.Mutex
	dispatched []string
	onDispatch func(workID string) (api.LegStatus, string)
}

func (w *recordingDispatchWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*TopologyUnit, error) {
	unit, err := w.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.dispatched = append(w.dispatched, unit.WorkID)
	fn := w.onDispatch
	w.mu.Unlock()
	if fn != nil {
		status, summary := fn(unit.WorkID)
		unit.Status = status
		unit.Summary = summary
		if uErr := w.MemoryTopologyWorkers.UpdateUnit(ctx, "settle-"+unitID, batchID, *unit); uErr != nil {
			return nil, uErr
		}
	}
	return unit, nil
}

func newTestAgents(t *testing.T, profiles ...string) AgentRegistry {
	t.Helper()
	reg := NewMemoryAgentRegistry()
	for _, p := range profiles {
		if err := reg.Register(agentdef.Profile{ID: p}); err != nil {
			t.Fatalf("register %s: %v", p, err)
		}
	}
	return reg
}

func TestPipelineBlockedStageStopsNextStageAndCarriesReason(t *testing.T) {
	const blocker = "Missing database credentials"
	workers := &recordingDispatchWorkers{
		MemoryTopologyWorkers: NewMemoryTopologyWorkers(),
		onDispatch: func(workID string) (api.LegStatus, string) {
			if workID == "first" {
				return api.LegStatusFailed, blocker
			}
			return api.LegStatusComplete, "done"
		},
	}
	controls := &captureFailControls{}
	orch := NewOrchestratorImpl(OrchestratorDeps{
		Workers: workers,
		Agents:  newTestAgents(t, "researcher", "implementer"),
		Workflows: &WorkflowRunLifecycle{
			Runs:     staticRunReader{phase: "research"},
			Controls: controls,
			Policy:   noopRunPolicy{},
		},
	})

	_, err := orch.Run(t.Context(), RunRequest{
		SessionID: "coord-pipe",
		Topology: TopologySpec{
			Pattern: TopologyPipeline,
			Task:    "run stages",
			Pipeline: &PipelineSpec{
				Stages: []PipelineStage{
					{Name: "first", AgentProfile: "researcher"},
					{Name: "second", AgentProfile: "implementer", InputFrom: []string{"first"}},
				},
			},
		},
		Input: map[string]any{
			"project_id":      "proj-1",
			"project_dir":     t.TempDir(),
			"workflow_run_id": "wf-pipe-1",
		},
	})
	if err == nil {
		t.Fatal("expected pipeline failure when first stage fails")
	}
	if !strings.Contains(err.Error(), blocker) {
		t.Fatalf("pipeline error = %q, want to contain %q", err.Error(), blocker)
	}
	workers.mu.Lock()
	dispatched := append([]string(nil), workers.dispatched...)
	workers.mu.Unlock()
	if len(dispatched) != 1 || dispatched[0] != "first" {
		t.Fatalf("dispatched stages = %v, want only [first]", dispatched)
	}
	controls.mu.Lock()
	defer controls.mu.Unlock()
	if !controls.failed {
		t.Fatal("expected workflow Controls.Fail to be called")
	}
	if controls.failure.Message != blocker {
		t.Fatalf("WorkflowFailure.Message = %q, want %q", controls.failure.Message, blocker)
	}
}

func TestFanOutBlockedUnitFailsRunAndCarriesReason(t *testing.T) {
	const blocker = "Upstream API schema unavailable"
	workers := &recordingDispatchWorkers{
		MemoryTopologyWorkers: NewMemoryTopologyWorkers(),
		onDispatch: func(workID string) (api.LegStatus, string) {
			if workID == fanOutSubtaskKey(1) {
				return api.LegStatusFailed, blocker
			}
			return api.LegStatusComplete, "ok"
		},
	}
	controls := &captureFailControls{}
	orch := NewOrchestratorImpl(OrchestratorDeps{
		Workers: workers,
		Agents:  newTestAgents(t, ProfilePathExplorer),
		Workflows: &WorkflowRunLifecycle{
			Runs:     staticRunReader{phase: "recon"},
			Controls: controls,
			Policy:   noopRunPolicy{},
		},
	})

	_, err := orch.Run(t.Context(), RunRequest{
		SessionID: "coord-fanout",
		Topology: TopologySpec{
			Pattern: TopologyFanOut,
			Task:    "inspect subsystems",
			FanOut: &FanOutSpec{
				ProfileID:   ProfilePathExplorer,
				Subtasks:    []string{"check auth", "check billing"},
				Aggregation: AggregationMerge,
			},
		},
		Input: map[string]any{
			"project_id":      "proj-1",
			"project_dir":     t.TempDir(),
			"workflow_run_id": "wf-fanout-1",
		},
	})
	if err == nil {
		t.Fatal("expected fan_out failure when a subtask is blocked")
	}
	if !strings.Contains(err.Error(), blocker) {
		t.Fatalf("fan_out error = %q, want to contain %q", err.Error(), blocker)
	}
	controls.mu.Lock()
	defer controls.mu.Unlock()
	if !controls.failed {
		t.Fatal("expected workflow Controls.Fail to be called")
	}
	if controls.failure.Message != blocker {
		t.Fatalf("WorkflowFailure.Message = %q, want %q", controls.failure.Message, blocker)
	}
}
