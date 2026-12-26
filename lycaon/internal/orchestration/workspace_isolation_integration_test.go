//go:build integration

package orchestration_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPackIsolatedLegsNoCrossWrite(t *testing.T) {
	ctx := context.Background()
	sessStore := storetest.New(t, testdbseed.DefaultProjectID)
	sqlDB := sessStore.DB()
	sessMgr := session.NewHost(sessStore, session.Models{Client: llm.NewMockProvider(nil), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := sessMgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureOrchestrate)
	testutil.FailErr(t, "sessMgr.Create failed", err)
	projectDir := testdbseed.OrchestrationWorkspace(t, sqlDB, sess.ID)
	testutil.FailErr(t, "seed project file", os.WriteFile(filepath.Join(projectDir, "seed.txt"), []byte("v1"), 0o644))

	services := worker.NewSQLServices(sqlDB, 4)
	queue, tasks := services.Queue, services.Tasks
	branchDir := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	wsMgr := workspace.NewManager(branchDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	queue.Branches.SetWorkerWorkspaceManager(wsMgr)
	queue.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetProjectStore(project.NewSQLRegistry(sqlDB))
	records := workerrecords.New(sqlDB)
	rt := workertopology.New(records, queue, tasks)

	var claimMu sync.Mutex
	seenRoots := map[string]string{}
	workers := &isolatedDispatchWorkers{
		TopologyWorkers: rt,
		onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
			unit, err := rt.DispatchUnit(dCtx, batchID, unitID)
			if err != nil {
				return nil, err
			}
			claimMu.Lock()
			defer claimMu.Unlock()
			claimed, err := queue.ClaimNext(dCtx, worker.ClaimRequest{
				ProjectID:       testdbseed.DefaultProjectID,
				ClaimedBy:       "isolated-integration-test",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			if err != nil {
				return nil, err
			}
			branched, err := queue.Branches.ClaimWorkerBranch(dCtx, claimed.ID)
			if err != nil {
				return nil, err
			}
			branched.ClaimToken = claimed.ClaimToken
			if branched.WorkspaceRoot == "" || branched.WorkspaceRoot == projectDir {
				t.Errorf("isolated read-only leg %s got WorkspaceRoot=%q, want isolated copy", unitID, branched.WorkspaceRoot)
			}
			seenRoots[unitID] = branched.WorkspaceRoot
			if _, err := queue.Complete(dCtx, branched, api.WorkerResult{Status: "complete", Summary: "ok"}); err != nil {
				return nil, err
			}
			return rt.GetUnit(dCtx, batchID, unitID)
		},
	}

	reg := orchestrationtest.Registry(t)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: workers,
		Agents:  reg,
	})

	_, err = orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID,
		Topology: orchestration.TopologySpec{
			Pattern:       orchestration.TopologyPack,
			WorkspaceMode: orchestration.WorkspaceIsolated,
			Task:          "probe",
			Pack: &orchestration.PackSpec{
				ProfileID:     orchestration.ProfilePathExplorer,
				Count:         2,
				MergeStrategy: orchestration.MergeFirstValid,
			},
		},
		Input: map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
	})
	testutil.FailErr(t, "orch.Run failed", err)

	if len(seenRoots) != 2 {
		t.Fatalf("isolated legs = %d, want 2", len(seenRoots))
	}
	for unitID, root := range seenRoots {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("isolated read-only leg %s left folder %q behind after completion", unitID, root)
		}
	}
}
