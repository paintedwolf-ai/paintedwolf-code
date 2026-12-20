//go:build integration

package orchestration_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type gatedDispatchWorkers struct {
	*orchestration.MemoryTopologyWorkers
	dispatchEntered chan struct{}
	releaseDispatch chan struct{}
	dispatchErr     error
}

func (g *gatedDispatchWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	if g.dispatchEntered != nil {
		g.dispatchEntered <- struct{}{}
	}
	if g.releaseDispatch != nil {
		select {
		case <-g.releaseDispatch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if g.dispatchErr != nil {
		return nil, g.dispatchErr
	}
	return g.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID)
}

func assertStageFailure(t *testing.T, err error, wantStage string) {
	t.Helper()
	var failure *orchestration.RunFailure
	if !errors.As(err, &failure) {
		t.Fatalf("run returned %v, want *RunFailure", err)
	}
	if failure.Code != orchestration.RunFailureCodeStageFailed {
		t.Fatalf("failure code = %q, want %q", failure.Code, orchestration.RunFailureCodeStageFailed)
	}
	if failure.Stage != wantStage {
		t.Fatalf("failure stage = %q, want %q", failure.Stage, wantStage)
	}
	if failure.Retryable {
		t.Fatalf("failure Retryable = true, want false")
	}
}

func TestFanOutCancelDuringDispatchReturnsStageFailure(t *testing.T) {
	ctx := t.Context()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	mem := orchestration.NewMemoryTopologyWorkers()
	gated := &gatedDispatchWorkers{
		MemoryTopologyWorkers: mem,
		dispatchEntered:       entered,
		releaseDispatch:       release,
	}
	_, _, sessMgr, sessStore := newFanOutTestOrchestrator(t, nil)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: gated,
		Agents:  orchestrationtest.Registry(t),
	})
	sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
	testutil.FailErr(t, "create session", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	finished := make(chan error, 1)
	go func() {
		_, runErr := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sess.ID,
			Topology:  fanOutSpec("task a", "task b"),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		finished <- runErr
	}()

	for range 2 {
		select {
		case <-entered:
		case runErr := <-finished:
			t.Fatalf("fan-out ended before both workers entered DispatchUnit: %v", runErr)
		case <-ctx.Done():
			t.Fatal("test context ended before workers entered DispatchUnit")
		}
	}

	batchID, ok, err := mem.BatchBySession(ctx, sess.ID)
	testutil.FailErr(t, "BatchBySession", err)
	if !ok {
		t.Fatal("missing active topology batch")
	}
	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "cancel active fan-out", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))
	unblock()

	assertStageFailure(t, <-finished, orchestration.TopologyBindStageFanOut)
	b, err := mem.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if b.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", b.Status)
	}
	units, err := mem.ListUnits(ctx, batchID)
	testutil.FailErr(t, "ListUnits", err)
	for _, u := range units {
		if u.Status != api.LegStatusCanceled {
			t.Fatalf("unit %s status = %q, want canceled", u.ID, u.Status)
		}
	}
	status, err := orch.Status(ctx, runID)
	testutil.FailErr(t, "Status", err)
	if status.Active || status.Phase != string(orchestration.TerminationReasonHumanAbort) {
		t.Fatalf("canceled run status = %+v, want inactive %q", status, orchestration.TerminationReasonHumanAbort)
	}
}

func TestPackCancelDuringDispatchReturnsStageFailure(t *testing.T) {
	ctx := t.Context()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	mem := orchestration.NewMemoryTopologyWorkers()
	gated := &gatedDispatchWorkers{
		MemoryTopologyWorkers: mem,
		dispatchEntered:       entered,
		releaseDispatch:       release,
	}
	_, _, sessMgr, sessStore := newPackTestOrchestrator(t, nil)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: gated,
		Agents:  orchestrationtest.Registry(t),
	})
	sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
	testutil.FailErr(t, "create session", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	finished := make(chan error, 1)
	go func() {
		_, runErr := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sess.ID,
			Topology:  packTopologySpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		finished <- runErr
	}()

	for range 2 {
		select {
		case <-entered:
		case runErr := <-finished:
			t.Fatalf("pack ended before both probes entered DispatchUnit: %v", runErr)
		case <-ctx.Done():
			t.Fatal("test context ended before probes entered DispatchUnit")
		}
	}

	batchID, ok, err := mem.BatchBySession(ctx, sess.ID)
	testutil.FailErr(t, "BatchBySession", err)
	if !ok {
		t.Fatal("missing active topology batch")
	}
	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "cancel active pack", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))
	unblock()

	assertStageFailure(t, <-finished, orchestration.TopologyBindStagePack)
	b, err := mem.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if b.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", b.Status)
	}
}

func TestPipelineCancelDuringDispatchReturnsStageFailure(t *testing.T) {
	ctx := t.Context()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	mem := orchestration.NewMemoryTopologyWorkers()
	gated := &gatedDispatchWorkers{
		MemoryTopologyWorkers: mem,
		dispatchEntered:       entered,
		releaseDispatch:       release,
	}
	_, _, sessMgr, sessStore := newFanOutTestOrchestrator(t, nil)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: gated,
		Agents:  orchestrationtest.Registry(t),
	})
	sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
	testutil.FailErr(t, "create session", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	spec := orchestration.TopologySpec{
		Pattern: orchestration.TopologyPipeline,
		Task:    "pipeline cancel task",
		Pipeline: &orchestration.PipelineSpec{
			Stages: []orchestration.PipelineStage{
				{Name: "explore", AgentProfile: orchestration.ProfilePathExplorer},
			},
		},
	}
	finished := make(chan error, 1)
	go func() {
		_, runErr := orch.Run(ctx, orchestration.RunRequest{
			SessionID: sess.ID,
			Topology:  spec,
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		finished <- runErr
	}()

	select {
	case <-entered:
	case runErr := <-finished:
		t.Fatalf("pipeline ended before entering DispatchUnit: %v", runErr)
	case <-ctx.Done():
		t.Fatal("test context ended before entering DispatchUnit")
	}

	batchID, ok, err := mem.BatchBySession(ctx, sess.ID)
	testutil.FailErr(t, "BatchBySession", err)
	if !ok {
		t.Fatal("missing active topology batch")
	}
	runID := orchestration.RunIDForBatchForTest(orch, batchID)
	testutil.FailErr(t, "cancel active pipeline", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))
	unblock()

	assertStageFailure(t, <-finished, "explore")
	b, err := mem.GetBatch(ctx, batchID)
	testutil.FailErr(t, "GetBatch", err)
	if b.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", b.Status)
	}
}

func TestDispatchPreservesUnrelatedErrorAndContextCanceled(t *testing.T) {
	sentinel := errors.New("queue unavailable")
	for _, tc := range []struct {
		name      string
		cancelCtx bool
		wantErr   error
	}{
		{name: "unrelated_dispatch_error", wantErr: sentinel},
		{name: "context_canceled", cancelCtx: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			mem := orchestration.NewMemoryTopologyWorkers()
			gated := &gatedDispatchWorkers{
				MemoryTopologyWorkers: mem,
				dispatchEntered:       entered,
				releaseDispatch:       release,
				dispatchErr:           tc.wantErr,
			}
			if tc.cancelCtx {
				gated.dispatchErr = nil
			}
			_, _, sessMgr, sessStore := newFanOutTestOrchestrator(t, nil)
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: gated,
				Agents:  orchestrationtest.Registry(t),
			})
			sess, err := sessMgr.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
			testutil.FailErr(t, "create session", err)
			projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

			finished := make(chan error, 1)
			go func() {
				_, runErr := orch.Run(ctx, orchestration.RunRequest{
					SessionID: sess.ID,
					Topology:  fanOutSpec("task a"),
					Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
				})
				finished <- runErr
			}()

			<-entered
			if tc.cancelCtx {
				cancel()
			} else {
				close(release)
			}

			runErr := <-finished
			if !errors.Is(runErr, tc.wantErr) {
				t.Fatalf("run returned %v, want %v", runErr, tc.wantErr)
			}
			var rf *orchestration.RunFailure
			if errors.As(runErr, &rf) {
				t.Fatalf("run returned *RunFailure %+v, want raw error %v", rf, tc.wantErr)
			}
		})
	}
}

type cancelSingleProbeWorkers struct {
	*orchestration.MemoryTopologyWorkers
	cancelWorkID string
}

func (w *cancelSingleProbeWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	u, err := w.MemoryTopologyWorkers.DispatchUnit(ctx, batchID, unitID)
	if err != nil {
		return nil, err
	}
	if u.WorkID == w.cancelWorkID {
		u.Status = api.LegStatusCanceled
		if err := w.MemoryTopologyWorkers.UpdateUnit(ctx, batchID, *u); err != nil {
			return nil, err
		}
		return u, nil
	}
	return w.MemoryTopologyWorkers.SettleUnit(batchID, unitID, api.WorkerResult{
		Status:  "complete",
		Summary: "shared usable answer",
	})
}

func TestPackIndividualCanceledProbePreservesMergePolicyAndErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strategy orchestration.MergeStrategy
		count    int
	}{
		{name: "first_valid", strategy: orchestration.MergeFirstValid, count: 2},
		{name: "union", strategy: orchestration.MergeUnion, count: 2},
		{name: "consensus", strategy: orchestration.MergeConsensus, count: 3},
	} {
		t.Run("usable_alongside_canceled/"+tc.name, func(t *testing.T) {
			ctx := t.Context()
			mem := orchestration.NewMemoryTopologyWorkers()
			workers := &cancelSingleProbeWorkers{MemoryTopologyWorkers: mem, cancelWorkID: "probe-0"}
			_, _, sessMgr, sessStore := newPackTestOrchestrator(t, nil)
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: workers,
				Agents:  orchestrationtest.Registry(t),
			})
			sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
			testutil.FailErr(t, "create session", err)
			projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

			res, err := orch.Run(ctx, orchestration.RunRequest{
				SessionID: sess.ID,
				Topology:  packTopologySpec(tc.count, tc.strategy),
				Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
			})
			testutil.FailErr(t, "pack with usable probe alongside canceled probe", err)
			if res.FinalOutput != "shared usable answer" {
				t.Fatalf("FinalOutput = %q, want %q", res.FinalOutput, "shared usable answer")
			}
		})
	}

	t.Run("unrelated_all_failed_preserves_raw_merge_error", func(t *testing.T) {
		ctx := t.Context()
		rec := &recordingWorkers{failStages: map[string]bool{"probe-0": true, "probe-1": true}}
		orch, _, sessMgr, sessStore := newPackTestOrchestrator(t, rec)
		sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
		testutil.FailErr(t, "create session", err)
		projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

		_, err = orch.Run(ctx, orchestration.RunRequest{
			SessionID: sess.ID,
			Topology:  packTopologySpec(2, orchestration.MergeFirstValid),
			Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
		})
		if err == nil {
			t.Fatal("expected merge error when all probes fail")
		}
		var rf *orchestration.RunFailure
		if errors.As(err, &rf) {
			t.Fatalf("unrelated merge failure wrapped as *RunFailure %+v, want raw merge error", rf)
		}
	})

	for _, strategy := range []orchestration.MergeStrategy{
		orchestration.MergeFirstValid,
		orchestration.MergeConsensus,
		orchestration.MergeUnion,
	} {
		t.Run("genuine_batch_abort/"+string(strategy), func(t *testing.T) {
			ctx := t.Context()
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()

			mem := orchestration.NewMemoryTopologyWorkers()
			gated := &gatedDispatchWorkers{
				MemoryTopologyWorkers: mem,
				dispatchEntered:       entered,
				releaseDispatch:       release,
			}
			_, _, sessMgr, sessStore := newPackTestOrchestrator(t, nil)
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: gated,
				Agents:  orchestrationtest.Registry(t),
			})
			sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
			testutil.FailErr(t, "create session", err)
			projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

			finished := make(chan error, 1)
			go func() {
				_, runErr := orch.Run(ctx, orchestration.RunRequest{
					SessionID: sess.ID,
					Topology:  packTopologySpec(2, strategy),
					Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
				})
				finished <- runErr
			}()

			for range 2 {
				<-entered
			}
			batchID, ok, err := mem.BatchBySession(ctx, sess.ID)
			testutil.FailErr(t, "BatchBySession", err)
			if !ok {
				t.Fatal("missing active topology batch")
			}
			runID := orchestration.RunIDForBatchForTest(orch, batchID)
			testutil.FailErr(t, "cancel active pack", orch.Cancel(ctx, runID, orchestration.TerminationReasonHumanAbort))
			unblock()

			assertStageFailure(t, <-finished, orchestration.TopologyBindStagePack)
		})
	}
}
