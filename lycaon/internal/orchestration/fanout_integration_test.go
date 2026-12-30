//go:build integration

package orchestration_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func fanOutSpec(subtasks ...string) orchestration.TopologySpec {
	return orchestration.TopologySpec{
		Pattern:       orchestration.TopologyFanOut,
		Task:          "fan out task",
		WorkspaceMode: orchestration.WorkspaceShared,
		FanOut: &orchestration.FanOutSpec{
			ProfileID:   orchestration.ProfilePathExplorer,
			Subtasks:    subtasks,
			MaxWorkers:  5,
			Aggregation: orchestration.AggregationMerge,
		},
	}
}

func newFanOutTestOrchestrator(t *testing.T, rec *recordingWorkers) (*orchestration.OrchestratorImpl, *orchestration.MemoryTopologyWorkers, *session.Host, *store.Repositories) {
	t.Helper()
	mem := orchestration.NewMemoryTopologyWorkers()
	sessStore := storetest.New(t, testdbseed.DefaultProjectID)
	sessMgr := session.NewHost(sessStore, session.Models{Client: llm.NewMockProvider(nil), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	if rec == nil {
		rec = &recordingWorkers{}
	}
	rec.TopologyWorkers = mem
	if rec.order == nil {
		rec.order = make([]string, 0, 8)
	}
	reg := orchestrationtest.Registry(t)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: rec,
		Agents:  reg,
	})
	return orch, mem, sessMgr, sessStore
}

func TestFanOutUnknownProfileFails(t *testing.T) {
	ctx := context.Background()
	orch, _, _, sessStore := newFanOutTestOrchestrator(t, nil)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessMgr.Create failed", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	_, err = orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID,
		Topology: orchestration.TopologySpec{
			Pattern:       orchestration.TopologyFanOut,
			WorkspaceMode: orchestration.WorkspaceShared,
			FanOut: &orchestration.FanOutSpec{
				ProfileID: "missing-agent",
				Subtasks:  []string{"one"},
			},
		},
		Input: map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
	})
	if err == nil {
		t.Fatal("expected unknown profile error")
	}
}

func TestFanOutParallelDispatch(t *testing.T) {
	ctx := t.Context()
	rec := &recordingWorkers{
		order:      make([]string, 0, 4),
		barrierSet: map[string]bool{"subtask-0": true, "subtask-1": true, "subtask-2": true},
	}
	orch, _, _, sessStore := newFanOutTestOrchestrator(t, rec)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessMgr.Create failed", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	_, err = orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID,
		Topology:  fanOutSpec("task a", "task b", "task c"),
		Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
	})
	testutil.FailErr(t, "orch.Run failed", err)
	if len(rec.order) != 3 || rec.barrierSeen != 3 {
		t.Fatalf("dispatch count = %d barrier = %d want 3", len(rec.order), rec.barrierSeen)
	}
}

func TestFanOutReconYamlMockRun(t *testing.T) {
	orch, rec, _, sessStore := newPipelineIntegrationOrchestrator(t)
	ctx := context.Background()

	spec, err := orch.LoadTopology(ctx, bundledTopologyPath(t, "fan-out-recon.yaml"))
	testutil.FailErr(t, "orch.LoadTopology failed", err)
	if spec.Pattern != orchestration.TopologyFanOut {
		t.Fatalf("pattern = %q", spec.Pattern)
	}

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessMgr.Create failed", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sessStore.DB(), sess.ID)

	result, err := orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID,
		Topology:  *spec,
		Input:     map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
	})
	testutil.FailErr(t, "orch.Run failed", err)
	if len(rec.order) != 3 {
		t.Fatalf("dispatch count = %d want 3", len(rec.order))
	}
	if result.FinalOutput == "" {
		t.Fatal("expected merged final output")
	}
	if result.StageOutputs["subtask-0"] == "" || result.StageOutputs["subtask-2"] == "" {
		t.Fatalf("stage outputs = %v", result.StageOutputs)
	}
}
