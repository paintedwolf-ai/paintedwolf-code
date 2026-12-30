package orchestration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUnreadable = errors.New("store cannot be read")

// flappingStore cannot make the one read it names twice, then twice can. A run
// also asks whether it was ended after a failed read, so a shorter pattern could
// give every good answer to that question.
type flappingStore struct {
	*MemoryTopologyWorkers
	mu         sync.Mutex
	failing    string
	failed     int
	reads      int
	dispatched map[string]int
}

func (s *flappingStore) read(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing != name {
		return nil
	}
	unreadable := s.reads%4 < 2
	s.reads++
	if unreadable {
		s.failed++
		return errUnreadable
	}
	return nil
}

func (s *flappingStore) GetUnit(ctx context.Context, batchID, unitID string) (*TopologyUnit, error) {
	if err := s.read("unit"); err != nil {
		return nil, err
	}
	return s.MemoryTopologyWorkers.GetUnit(ctx, batchID, unitID)
}

func (s *flappingStore) ListUnits(ctx context.Context, batchID string) ([]TopologyUnit, error) {
	if err := s.read("units"); err != nil {
		return nil, err
	}
	return s.MemoryTopologyWorkers.ListUnits(ctx, batchID)
}

func (s *flappingStore) BatchByWorkflowRun(ctx context.Context, runID string) (string, bool, error) {
	if err := s.read("batch"); err != nil {
		return "", false, err
	}
	return s.MemoryTopologyWorkers.BatchByWorkflowRun(ctx, runID)
}

func (s *flappingStore) DispatchUnit(ctx context.Context, batchID, unitID string) (*TopologyUnit, error) {
	if err := s.read("dispatch"); err != nil {
		return nil, &runstate.NotWrittenError{Cause: err}
	}
	if s.read("pause") != nil {
		return nil, &runstate.NotRunnableError{RunID: "run", Status: api.WorkflowRunStatusPaused, Reason: "paused"}
	}
	if _, err := s.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.dispatched[unitID]++
	s.mu.Unlock()
	return s.SettleUnit(batchID, unitID, api.WorkerResult{Status: "complete", Summary: "done"})
}

func (s *flappingStore) UpdateUnit(ctx context.Context, operationID, batchID string, unit TopologyUnit) error {
	if err := s.read("update"); err != nil {
		return err
	}
	return s.MemoryTopologyWorkers.UpdateUnit(ctx, operationID, batchID, unit)
}

func (s *flappingStore) AssertRunnable(context.Context, string) error { return s.read("runnable") }

func (s *flappingStore) Get(_ context.Context, runID string) (*api.WorkflowRun, error) {
	if err := s.read("run"); err != nil {
		return nil, err
	}
	return &api.WorkflowRun{ID: runID, Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"}, nil
}

func (s *flappingStore) RecordTopologyStages(context.Context, string, map[string]string, map[string][]string, string) error {
	if err := s.read("mark"); err != nil {
		return &runstate.NotWrittenError{Cause: err}
	}
	return nil
}

func (s *flappingStore) TryAutoAdvanceWithEntry(_ context.Context, runID string) (*api.WorkflowRun, int64, error) {
	return &api.WorkflowRun{ID: runID, Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"}, 0, nil
}

// A run keeps its place through failed reads and a pause, dispatches each worker
// once and finishes; only an answer from the store can end it. While a read
// fails the run says so, and it says so no longer once it finished.
func TestTopologyRunOutlivesFailedReads(t *testing.T) {
	stages := []PipelineStage{{Name: "first", AgentProfile: ProfileCodeReviewer}, {Name: "second", AgentProfile: ProfileCodeReviewer, InputFrom: []string{"first"}}}
	fanOut := FanOutSpec{Subtasks: []string{"first", "second"}, ProfileID: ProfileCodeReviewer}
	pack := PackSpec{Count: 2, ProfileID: ProfileCodeReviewer}
	for _, pattern := range []TopologyPattern{TopologyPipeline, TopologyFanOut, TopologyPack} {
		for _, failing := range []string{"batch", "units", "unit", "dispatch", "update", "pause", "mark", "runnable", "run"} {
			if (failing == "run" || failing == "runnable" || failing == "update") && pattern != TopologyPipeline {
				continue
			}
			t.Run(fmt.Sprintf("%s with failing %s", pattern, failing), func(t *testing.T) {
				ctx := t.Context()
				agents := NewMemoryAgentRegistry()
				testutil.FailErr(t, "register agent", agents.Register(agentdef.Profile{ID: ProfileCodeReviewer}))
				store := &flappingStore{MemoryTopologyWorkers: NewMemoryTopologyWorkers(), dispatched: map[string]int{}}
				var shown []runstate.UnreadFact
				var waits *runstate.UnreadWaits
				refused := false // The first show fails.
				waits = &runstate.UnreadWaits{Publish: func(_ context.Context, run runstate.RunRef) error {
					if !refused {
						refused = true
						return errUnreadable
					}
					shown = append(shown, waits.Of(run.ID))
					return nil
				}, PublishUnread: func(context.Context, runstate.RunRef) {}}
				o := NewOrchestratorImpl(OrchestratorDeps{Workers: store, Agents: agents, Workflows: &WorkflowRunLifecycle{Runs: store, Policy: store, Topology: store, UnreadWaits: waits}})
				wf := &workflowRunContext{runID: "run", id: "workflow", version: "1.0.0", stagePhases: map[string]map[string]bool{"first": {"work": true}, "second": {"work": true}}}
				req := RunRequest{SessionID: "session", Input: map[string]any{"project_id": "project", "project_dir": t.TempDir()}, Topology: TopologySpec{Pattern: pattern, Task: "task", WorkspaceMode: WorkspaceShared}}
				setup := &runState{stageUnits: map[string]string{}, completed: map[string]bool{}, outputs: map[string]string{}, workflowRunID: wf.runID}
				var run func(context.Context, RunRequest, *workflowRunContext) (*RunResult, error)
				var err error
				switch pattern {
				case TopologyPipeline:
					req.Topology.Pipeline, run = &PipelineSpec{Stages: stages}, o.runPipeline
					_, err = o.ensurePipelineBatch(ctx, req, "", "session", "/repo", stages, setup)
				case TopologyFanOut:
					req.Topology.FanOut, run = &fanOut, o.runFanOut
					_, _, err = o.setupFanOutBatch(ctx, req, wf, "session", "/repo", "task", ProfileCodeReviewer, fanOut, setup)
				default:
					req.Topology.Pack, run = &pack, o.runPack
					_, _, err = o.setupPackBatch(ctx, req, wf, "session", "/repo", "task", ProfileCodeReviewer, 2, setup)
				}
				testutil.FailErr(t, "record the run's workers", err)

				store.failing = failing
				_, err = run(ctx, req, wf)
				testutil.FailErr(t, "run the topology", err)
				if store.failed == 0 {
					t.Fatalf("the %s read was never made", failing)
				}
				waited := slices.ContainsFunc(shown, func(fact runstate.UnreadFact) bool { return fact != "" })
				if waited != (failing != "pause") || waited && shown[len(shown)-1] != "" || waits.Of(wf.runID) != "" {
					t.Fatalf("the run said it waits for %q", shown)
				}
				if len(store.dispatched) != 2 {
					t.Fatalf("dispatched = %v", store.dispatched)
				}
				for unit, count := range store.dispatched {
					if count != 1 {
						t.Fatalf("unit %s was dispatched %d times", unit, count)
					}
				}
			})
		}
	}
}
