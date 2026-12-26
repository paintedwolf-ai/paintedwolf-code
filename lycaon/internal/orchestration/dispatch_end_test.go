//go:build integration

package orchestration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type gatedDispatchWorkers struct {
	*orchestration.MemoryTopologyWorkers
	dispatchEntered chan string
	releaseDispatch chan struct{}
	dispatchErr     error
}

func (g *gatedDispatchWorkers) DispatchUnit(ctx context.Context, batchID, unitID string, binding *workspace.Binding) (*orchestration.TopologyUnit, error) {
	g.dispatchEntered <- batchID
	select {
	case <-g.releaseDispatch:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if g.dispatchErr != nil {
		return nil, g.dispatchErr
	}
	return g.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID, binding)
}

type gatedRun struct {
	workers  *gatedDispatchWorkers
	batchID  string
	finished chan error
}

// startGatedRun returns once every one of the run's workers waits in dispatch.
func startGatedRun(ctx context.Context, t *testing.T, spec orchestration.TopologySpec, workers int, dispatchErr error) *gatedRun {
	t.Helper()
	gated := &gatedDispatchWorkers{
		MemoryTopologyWorkers: orchestration.NewMemoryTopologyWorkers(),
		dispatchEntered:       make(chan string, workers),
		releaseDispatch:       make(chan struct{}),
		dispatchErr:           dispatchErr,
	}
	orch, request := newDispatchRun(t, gated, spec)
	run := &gatedRun{workers: gated, finished: make(chan error, 1)}
	go func() {
		_, err := orch.Run(ctx, request)
		run.finished <- err
	}()
	for range workers {
		select {
		case run.batchID = <-gated.dispatchEntered:
		case err := <-run.finished:
			t.Fatalf("run ended before every worker reached dispatch: %v", err)
		}
	}
	return run
}

func newDispatchRun(t *testing.T, workers orchestration.TopologyWorkers, spec orchestration.TopologySpec) (*orchestration.OrchestratorImpl, orchestration.RunRequest) {
	t.Helper()
	_, _, sessions, store := newPackTestOrchestrator(t, nil)
	sess, err := sessions.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
	testutil.FailErr(t, "create session", err)
	return orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{Workers: workers, Agents: orchestrationtest.Registry(t)}),
		orchestration.RunRequest{
			SessionID: sess.ID,
			Topology:  spec,
			Input: map[string]any{
				"project_dir": testdbseed.OrchestrationWorkspace(t, store.DB(), sess.ID),
				"project_id":  testdbseed.DefaultProjectID,
			},
		}
}

// The end of a run cancels its workers. An orchestration that is dispatching
// them then ends with an error, whatever the pattern or merge policy.
func TestWorkersCanceledDuringDispatchEndTheOrchestration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		spec    orchestration.TopologySpec
		workers int
	}{
		{"fan-out", fanOutSpec("task a", "task b"), 2},
		{"pack first valid", packTopologySpec(2, orchestration.MergeFirstValid), 2},
		{"pack union", packTopologySpec(2, orchestration.MergeUnion), 2},
		{"pack consensus", packTopologySpec(2, orchestration.MergeConsensus), 2},
		{"pipeline", orchestration.TopologySpec{
			Pattern: orchestration.TopologyPipeline,
			Task:    "pipeline cancel task",
			Pipeline: &orchestration.PipelineSpec{Stages: []orchestration.PipelineStage{
				{Name: "explore", AgentProfile: orchestration.ProfilePathExplorer},
			}},
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := startGatedRun(t.Context(), t, tc.spec, tc.workers, nil)
			units, err := run.workers.ListUnits(t.Context(), run.batchID)
			testutil.FailErr(t, "list units", err)
			for _, unit := range units {
				unit.Status = api.LegStatusCanceled
				testutil.FailErr(t, "cancel worker", run.workers.UpdateUnit(t.Context(), run.batchID, unit))
			}
			close(run.workers.releaseDispatch)
			if err := <-run.finished; err == nil {
				t.Fatal("an orchestration without workers reports success")
			}
		})
	}
}

// A dispatch that fails ends the orchestration with its own error.
func TestDispatchKeepsItsError(t *testing.T) {
	unavailable := errors.New("queue unavailable")
	t.Run("dispatch fails", func(t *testing.T) {
		run := startGatedRun(t.Context(), t, fanOutSpec("task a"), 1, unavailable)
		close(run.workers.releaseDispatch)
		requireRawError(t, <-run.finished, unavailable)
	})
	t.Run("caller goes away", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := startGatedRun(ctx, t, fanOutSpec("task a"), 1, nil)
		cancel()
		requireRawError(t, <-run.finished, context.Canceled)
	})
	t.Run("every probe fails", func(t *testing.T) {
		workers := &recordingWorkers{
			TopologyWorkers: orchestration.NewMemoryTopologyWorkers(),
			failStages:      map[string]bool{"probe-0": true, "probe-1": true},
		}
		orch, request := newDispatchRun(t, workers, packTopologySpec(2, orchestration.MergeFirstValid))
		_, err := orch.Run(t.Context(), request)
		requireRawError(t, err, nil)
	})
}

func requireRawError(t *testing.T, err, want error) {
	t.Helper()
	var failure *orchestration.RunFailure
	if err == nil || want != nil && !errors.Is(err, want) || errors.As(err, &failure) {
		t.Fatalf("run returned %v, want its own error %v and no stage failure", err, want)
	}
}

type cancelSingleProbeWorkers struct {
	*orchestration.MemoryTopologyWorkers
	cancelWorkID string
}

func (w *cancelSingleProbeWorkers) DispatchUnit(ctx context.Context, batchID, unitID string, binding *workspace.Binding) (*orchestration.TopologyUnit, error) {
	u, err := w.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID, binding)
	if err != nil {
		return nil, err
	}
	if u.WorkID == w.cancelWorkID {
		u.Status = api.LegStatusCanceled
		if err := w.UpdateUnit(ctx, batchID, *u); err != nil {
			return nil, err
		}
		return u, nil
	}
	return w.SettleUnit(batchID, unitID, api.WorkerResult{
		Status:  "complete",
		Summary: "shared usable answer",
	})
}

func TestPackMergesUsableProbesBesideACanceledOne(t *testing.T) {
	for _, tc := range []struct {
		strategy orchestration.MergeStrategy
		count    int
	}{
		{orchestration.MergeFirstValid, 2},
		{orchestration.MergeUnion, 2},
		{orchestration.MergeConsensus, 3},
	} {
		t.Run(string(tc.strategy), func(t *testing.T) {
			workers := &cancelSingleProbeWorkers{MemoryTopologyWorkers: orchestration.NewMemoryTopologyWorkers(), cancelWorkID: "probe-0"}
			orch, request := newDispatchRun(t, workers, packTopologySpec(tc.count, tc.strategy))
			res, err := orch.Run(t.Context(), request)
			testutil.FailErr(t, "run pack", err)
			if res.FinalOutput != "shared usable answer" {
				t.Fatalf("output = %q, want the usable probes' answer", res.FinalOutput)
			}
		})
	}
}
