//go:build integration

package orchestration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/settings"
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
	_ = session.NewHost(sessStore, session.Models{Client: llm.NewMockProvider(nil), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessMgr.Create failed", err)
	projectDir := t.TempDir()
	rootID := testdbseed.InsertProjectRoot(t, sqlDB, sess.ProjectID, projectDir)
	testdbseed.BindSessionWorkspace(t, sqlDB, sess.ID, projectDir)
	testutil.FailErr(t, "seed project file", os.WriteFile(filepath.Join(projectDir, "seed.txt"), []byte("v1"), 0o644))

	services := worker.NewSQLServices(sqlDB, 4)
	queue, tasks := services.Queue, services.Tasks
	records := workerrecords.New(sqlDB)
	wireIsolatedWorkspaceFixture(t, sqlDB, records, queue, tasks)
	rt := workertopology.New(records, queue, tasks)
	rt.Coordination = admissiontest.Allow()

	var claimMu sync.Mutex
	const legs = 2
	var live []*api.WorkerTask
	workers := &isolatedDispatchWorkers{
		TopologyWorkers: rt,
		onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
			// ClaimNext takes the oldest ready job, irrespective of the caller.
			claimMu.Lock()
			defer claimMu.Unlock()
			unit, err := rt.DispatchUnit(dCtx, batchID, unitID)
			if err != nil {
				return nil, err
			}
			claimed, err := queue.ClaimNext(dCtx, worker.ClaimRequest{
				ProjectID:       testdbseed.DefaultProjectID,
				ClaimedBy:       "isolated-integration-test",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			if err != nil {
				return nil, err
			}
			if claimed == nil || claimed.ID != unit.JobID {
				return nil, fmt.Errorf("isolated leg %s did not claim its job %s", unitID, unit.JobID)
			}
			branched, err := queue.Branches.ClaimWorkerBranch(dCtx, claimed.ID)
			if err != nil {
				return nil, err
			}
			branched.ClaimToken = claimed.ClaimToken
			if !branched.IsolatedWorkspace || branched.WorkspaceRoot == "" || branched.WorkspaceRoot == projectDir {
				return nil, fmt.Errorf("isolated leg %s got root %q", unitID, branched.WorkspaceRoot)
			}
			live = append(live, branched)
			if len(live) < legs {
				return unit, nil
			}
			if err := checkPackViews(projectDir, rootID, live); err != nil {
				return nil, err
			}
			for _, leg := range live {
				ok, err := queue.Complete(dCtx, leg, api.WorkerResult{
					Status:  "complete",
					Summary: "ok",
					CompletionReport: &api.WorkerCompletionReport{
						LegStatus: api.CompletionLegStatusComplete,
					},
				})
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("lost claim for leg %s", leg.ID)
				}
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
				Count:         legs,
				MergeStrategy: orchestration.MergeFirstValid,
			},
		},
		Input: map[string]any{"project_dir": projectDir, "project_id": testdbseed.DefaultProjectID},
	})
	testutil.FailErr(t, "orch.Run failed", err)

	if len(live) != legs {
		t.Fatalf("isolated legs = %d, want %d", len(live), legs)
	}
	for _, leg := range live {
		if _, err := os.Stat(leg.WorkspaceRoot); !os.IsNotExist(err) {
			t.Fatalf("isolated leg %s left folder %q after completion: %v", leg.ID, leg.WorkspaceRoot, err)
		}
	}
}

func checkPackViews(project, rootID string, legs []*api.WorkerTask) error {
	views := make([]string, len(legs))
	for i, leg := range legs {
		roots, err := workspace.BranchRootRefs(leg.WorkspaceRoot)
		if err != nil {
			return err
		}
		root, err := projectroot.ActiveRoot(roots, rootID)
		if err != nil {
			return err
		}
		views[i] = root.Path
		if views[i] == "" || views[i] == project {
			return fmt.Errorf("leg %s lacks a private view of %s", leg.ID, rootID)
		}
		seed, err := os.ReadFile(filepath.Join(views[i], "seed.txt"))
		if err != nil {
			return fmt.Errorf("leg %s read seed: %w", leg.ID, err)
		}
		if string(seed) != "v1" {
			return fmt.Errorf("leg %s read seed %q, want v1", leg.ID, seed)
		}
	}
	views = append(views, project)
	for i, leg := range legs {
		// Isolate writes to an existing file (seed.txt) across concurrent private views.
		if err := os.WriteFile(filepath.Join(views[i], "seed.txt"), []byte("mutated-"+leg.ID), 0o600); err != nil {
			return err
		}
		for j, other := range views {
			if i == j {
				continue
			}
			gotSeed, err := os.ReadFile(filepath.Join(other, "seed.txt"))
			if err != nil {
				return fmt.Errorf("leg %s read sibling seed in %q: %w", leg.ID, other, err)
			}
			if string(gotSeed) != "v1" {
				return fmt.Errorf("leg %s write to seed.txt leaked into %q: got %q", leg.ID, other, string(gotSeed))
			}
		}
		if err := os.WriteFile(filepath.Join(views[i], "seed.txt"), []byte("v1"), 0o600); err != nil {
			return err
		}

		marker := filepath.Join(views[i], "private.txt")
		if err := os.WriteFile(marker, []byte(leg.ID), 0o600); err != nil {
			return err
		}
		for j, other := range views {
			if i == j {
				continue
			}
			if _, err := os.Lstat(filepath.Join(other, "private.txt")); err == nil {
				return fmt.Errorf("leg %s marker visible in %q", leg.ID, other)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("leg %s check marker in %q: %w", leg.ID, other, err)
			}
		}
		if err := os.Remove(marker); err != nil {
			return err
		}
	}
	return nil
}
