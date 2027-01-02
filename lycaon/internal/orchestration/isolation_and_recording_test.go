package orchestration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type isolatedDispatchWorkers struct {
	orchestration.TopologyWorkers
	onDispatch func(context.Context, string, string) (*orchestration.TopologyUnit, error)
}

func (w *isolatedDispatchWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	if w.onDispatch != nil {
		return w.onDispatch(ctx, batchID, unitID)
	}
	return w.TopologyWorkers.DispatchUnit(ctx, batchID, unitID)
}

func TestIsolatedTopologyClaimPreparesViewAcrossRestartsAndCleanup(t *testing.T) {
	cases := []struct {
		name         string
		pattern      orchestration.TopologyPattern
		profile      string
		withWorkflow bool
	}{
		{"pack/write/workflow", orchestration.TopologyPack, orchestration.ProfileImplementer, true},
		{"pack/read/workflow", orchestration.TopologyPack, orchestration.ProfilePathExplorer, true},
		{"fan_out/read/no_workflow", orchestration.TopologyFanOut, orchestration.ProfilePathExplorer, false},
		{"fan_out/write/workflow", orchestration.TopologyFanOut, orchestration.ProfileImplementer, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			testutil.FailErr(t, "seed state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v1\n"), 0o644))
			branchDir, wsMgr, sqlQueue := wireIsolatedWorkspaceFixture(t, f.sqlDB, f.records, f.queue, f.tasks)

			var run *api.WorkflowRun
			if tc.withWorkflow {
				var err error
				run, err = f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
					WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
				})
				testutil.FailErr(t, "start run", err)
			}

			spec := orchestration.TopologySpec{
				Pattern:       tc.pattern,
				WorkspaceMode: orchestration.WorkspaceIsolated,
				Task:          "isolated claim test",
			}
			if tc.pattern == orchestration.TopologyPack {
				spec.Pack = &orchestration.PackSpec{
					ProfileID: tc.profile,
					Count:     2,
				}
			} else {
				spec.FanOut = &orchestration.FanOutSpec{
					ProfileID: tc.profile,
					Subtasks:  []string{"part a", "part b"},
				}
			}

			var dispatchMu sync.Mutex
			startsByUnit := map[string]int{}
			claimedRoots := map[string]string{}

			makeOrch := func(mode string) *orchestration.OrchestratorImpl {
				rt := workertopology.New(f.records, f.queue, f.tasks)
				rt.Coordination = admissiontest.Allow()
				agentReg := orchestration.NewMemoryAgentRegistry()
				testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
				w := &isolatedDispatchWorkers{
					TopologyWorkers: rt,
					onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
						dispatchMu.Lock()
						defer dispatchMu.Unlock()
						switch mode {
						case "stop_before_dispatch":
							return nil, context.Canceled
						case "stop_after_job_before_claim":
							if _, err := rt.DispatchUnit(dCtx, batchID, unitID); err != nil {
								return nil, err
							}
							return nil, context.Canceled
						}
						unit, err := rt.DispatchUnit(dCtx, batchID, unitID)
						if err != nil {
							return nil, err
						}
						startsByUnit[unitID]++
						// Simulate an orphan folder already present for this job ID (interrupted claim
						// between folder creation and binding) before ClaimWorkerBranch runs.
						if _, orphanErr := wsMgr.CreateWorkerWorkspace(dCtx, f.dir, unit.JobID); orphanErr != nil {
							return nil, orphanErr
						}
						if err := claimAndCompleteIsolatedUnit(t, dCtx, f, sqlQueue, tc.profile, unitID, claimedRoots); err != nil {
							return nil, err
						}
						return rt.GetUnit(dCtx, batchID, unitID)
					},
				}
				var wfLifecycle *orchestration.WorkflowRunLifecycle
				if tc.withWorkflow {
					wfLifecycle = &orchestration.WorkflowRunLifecycle{
						Runs:     f.wfMgr.Store.Runs,
						Starts:   f.wfMgr.Starts,
						Controls: f.wfMgr.Controls,
						Policy:   f.wfMgr.Policy,
						Topology: f.wfMgr.Phases,
					}
				}
				return orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers:   w,
					Agents:    agentReg,
					Workflows: wfLifecycle,
				})
			}

			input := map[string]any{
				"project_id":  f.sess.ProjectID,
				"project_dir": f.dir,
			}
			if tc.withWorkflow {
				input["workflow_run_id"] = run.ID
				input["workflow_id"] = run.WorkflowID
				input["workflow_version"] = run.WorkflowVersion
			}
			req := orchestration.RunRequest{
				SessionID: f.sess.ID,
				Topology:  spec,
				Input:     input,
			}

			// Gap 1: restart ended before job admission; sandbox cleanup runs in the gap.
			if _, err := makeOrch("stop_before_dispatch").Run(ctx, req); !errors.Is(err, context.Canceled) {
				t.Fatalf("stop before dispatch err = %v, want context.Canceled", err)
			}
			_, err := workspace.ReconcileStaleSandboxes(ctx, branchDir, f.dir, nil, testutil.AllBut(func(context.Context) (map[string]struct{}, error) {
				return map[string]struct{}{}, nil
			}))
			testutil.FailErr(t, "reconcile in pre-job gap", err)

			// Gap 2: restart ended after job admission, before claim/start; cleanup runs in the gap.
			if _, err := makeOrch("stop_after_job_before_claim").Run(ctx, req); !errors.Is(err, context.Canceled) {
				t.Fatalf("stop after job admission err = %v, want context.Canceled", err)
			}
			_, err = workspace.ReconcileStaleSandboxes(ctx, branchDir, f.dir, nil, testutil.AllBut(func(context.Context) (map[string]struct{}, error) {
				return map[string]struct{}{}, nil
			}))
			testutil.FailErr(t, "reconcile in post-job pre-claim gap", err)

			// Settle the already-admitted pending jobs through the real claim path on restart.
			settlePendingIsolatedJobs(t, ctx, f, sqlQueue, wsMgr, tc.profile, claimedRoots)

			// Final restart finishes the phase (dispatching any unit that wasn't admitted yet, once each).
			_, err = makeOrch("run").Run(ctx, req)
			testutil.FailErr(t, "final restarted isolated run", err)

			for unitID, n := range startsByUnit {
				if n > 1 {
					t.Fatalf("unit %s started %d times, want at most 1", unitID, n)
				}
			}
			// Every read-only isolated folder must be cleaned up after completion;
			// write-scope workers keep their worker lane (never an orphan job folder).
			if tc.profile == orchestration.ProfilePathExplorer {
				for id, root := range claimedRoots {
					if _, err := os.Stat(root); !os.IsNotExist(err) {
						t.Fatalf("isolated read job %s left folder %q behind after completion", id, root)
					}
				}
			}
		})
	}
}

func wireIsolatedWorkspaceFixture(t *testing.T, sqlDB db.Handle, records *workerrecords.Store, queue worker.WorkerQueue, tasks worker.WorkerTasks) (string, *workspace.Manager, *worker.SQLQueue) {
	t.Helper()
	branchDir := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	wsMgr := workspace.NewManager(branchDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	recovery, err := wsMgr.CheckpointCoordinator()
	testutil.FailErr(t, "CheckpointCoordinator", err)
	wsMgr.WithRecovery(recovery)
	sqlQueue := queue.(*worker.SQLQueue)
	sqlQueue.Branches.SetWorkerWorkspaceManager(wsMgr)
	sqlQueue.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	projects := project.NewSQLRegistry(sqlDB)
	sqlQueue.Branches.SetProjectStore(projects)
	sqlQueue.Branches.SetSessionRootsResolver(func(ctx context.Context, _ string) ([]projectroot.RootRef, error) {
		p, err := projects.Get(ctx, testdbseed.DefaultProjectID)
		if err != nil {
			return nil, err
		}
		return project.RootRefsFrom(p), nil
	})
	sqlQueue.Branches.SetWorkerLanes(&worker.WorkerLanes{
		Lanes:       workerlane.New(wsMgr, records),
		Records:     records,
		Checkpoints: recovery,
		State:       workerlane.NewM14State(tasks),
	})
	return branchDir, wsMgr, sqlQueue
}

func claimAndCompleteIsolatedUnit(
	t *testing.T,
	dCtx context.Context,
	f *reworkFixture,
	sqlQueue *worker.SQLQueue,
	profile, unitID string,
	claimedRoots map[string]string,
) error {
	t.Helper()
	claimed, err := f.queue.ClaimNext(dCtx, worker.ClaimRequest{
		ProjectID:       f.sess.ProjectID,
		ClaimedBy:       "isolated-test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	if err != nil {
		return err
	}
	branched, err := sqlQueue.Branches.ClaimWorkerBranch(dCtx, claimed.ID)
	if err != nil {
		return err
	}
	branched.ClaimToken = claimed.ClaimToken
	if branched.WorkspaceRoot == "" || branched.WorkspaceRoot == f.dir {
		t.Errorf("isolated job %s fell back to project dir %q", branched.ID, f.dir)
	}
	if !branched.IsolatedWorkspace {
		t.Errorf("isolated job %s did not persist IsolatedWorkspace=true", branched.ID)
	}
	claimedRoots[unitID] = branched.WorkspaceRoot
	if profile == orchestration.ProfilePathExplorer {
		testutil.FailErr(t, "mutate project state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v2\n"), 0o644))
		got, readErr := os.ReadFile(filepath.Join(branched.WorkspaceRoot, "state.txt"))
		testutil.FailErr(t, "read isolated state.txt", readErr)
		if string(got) != "v1\n" {
			t.Errorf("read-only isolated worker saw %q after project edit, want v1", string(got))
		}
		testutil.FailErr(t, "restore project state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v1\n"), 0o644))
	}
	_, err = f.queue.Complete(dCtx, branched, api.WorkerResult{
		Status:           "complete",
		Summary:          "done:" + unitID,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
	})
	return err
}

func settlePendingIsolatedJobs(
	t *testing.T,
	ctx context.Context,
	f *reworkFixture,
	sqlQueue *worker.SQLQueue,
	wsMgr *workspace.Manager,
	profile string,
	claimedRoots map[string]string,
) {
	t.Helper()
	// Simulate an orphan folder on disk for each pending job (ended after folder,
	// before binding) so DiscardUnboundBranch cleans it up at ClaimWorkerBranch.
	pendingJobs, err := f.tasks.ListBySession(ctx, f.sess.ProjectID, f.sess.ID)
	testutil.FailErr(t, "list pending jobs", err)
	expectedPending := map[string]bool{}
	for _, pj := range pendingJobs {
		if pj.Status == api.WorkerStatusPending {
			expectedPending[pj.ID] = true
		}
	}
	if len(expectedPending) == 0 {
		t.Fatal("expected at least one pending job admitted before restart")
	}
	settledIDs := map[string]bool{}
	for _, pj := range pendingJobs {
		if pj.Status != api.WorkerStatusPending {
			continue
		}
		if _, err := wsMgr.CreateWorkerWorkspace(ctx, f.dir, pj.ID); err != nil {
			t.Fatalf("seed orphan folder for %s: %v", pj.ID, err)
		}
		claimed, err := f.queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       f.sess.ProjectID,
			ClaimedBy:       "restart-worker",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "ClaimNext pending job", err)
		if !expectedPending[claimed.ID] || settledIDs[claimed.ID] {
			t.Fatalf("claimed job %q not in remaining pending set %v", claimed.ID, expectedPending)
		}
		settledIDs[claimed.ID] = true
		branched, err := sqlQueue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
		testutil.FailErr(t, "ClaimWorkerBranch pending job", err)
		branched.ClaimToken = claimed.ClaimToken
		if branched.WorkspaceRoot == "" || branched.WorkspaceRoot == f.dir {
			t.Fatalf("pending job %s got WorkspaceRoot=%q, want isolated copy", branched.ID, branched.WorkspaceRoot)
		}
		if profile == orchestration.ProfilePathExplorer {
			testutil.FailErr(t, "mutate project state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v2\n"), 0o644))
			got, readErr := os.ReadFile(filepath.Join(branched.WorkspaceRoot, "state.txt"))
			testutil.FailErr(t, "read isolated state.txt", readErr)
			if string(got) != "v1\n" {
				t.Fatalf("read-only isolated worker saw %q after project edit, want v1", string(got))
			}
			testutil.FailErr(t, "restore project state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v1\n"), 0o644))
		}
		claimedRoots[claimed.ID] = branched.WorkspaceRoot
		_, err = f.queue.Complete(ctx, branched, api.WorkerResult{
			Status:           "complete",
			Summary:          "settled:" + claimed.ID,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
		})
		testutil.FailErr(t, "Complete pending job", err)
	}
	if len(settledIDs) != len(expectedPending) {
		t.Fatalf("settled pending jobs = %v, want %v", settledIDs, expectedPending)
	}
}

func TestIsolatedReadOnlyJobCompletionInspectsFolderForChanges(t *testing.T) {
	for _, mutated := range []bool{false, true} {
		name := "nothing_changed"
		if mutated {
			name = "something_changed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			testutil.FailErr(t, "seed state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v1\n"), 0o644))
			_, _, sqlQueue := wireIsolatedWorkspaceFixture(t, f.sqlDB, f.records, f.queue, f.tasks)

			jobID, err := f.queue.Enqueue(ctx, api.WorkerTask{
				ParentSessionID: f.sess.ID,
				ProjectID:       f.sess.ProjectID,
				WorkspacePath:   f.dir,
				WorkerFolders:   api.WorkerFolders{IsolatedWorkspace: true},
				AgentType:       orchestration.ProfilePathExplorer,
				Brief:           "isolated read inspect",
				Prompt:          "inspect workspace",
				Files:           []string{"**/*"},
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"**/*"}},
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue isolated read job", err)

			claimed, err := f.queue.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       f.sess.ProjectID,
				ClaimedBy:       "isolated-inspect-test",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim isolated read job", err)
			branched, err := sqlQueue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
			testutil.FailErr(t, "claim isolated branch", err)
			branched.ClaimToken = claimed.ClaimToken
			if branched.WorkspaceRoot == "" || branched.WorkspaceRoot == f.dir {
				t.Fatalf("isolated read job %s got WorkspaceRoot=%q, want isolated copy", jobID, branched.WorkspaceRoot)
			}

			if mutated {
				testutil.FailErr(t, "write file in isolated read folder",
					os.WriteFile(filepath.Join(branched.WorkspaceRoot, "unexpected.txt"), []byte("changed\n"), 0o644))
			}

			won, err := f.queue.Complete(ctx, branched, api.WorkerResult{
				Status:           "complete",
				Summary:          "finished isolated read",
				CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
			})
			testutil.FailErr(t, "complete isolated read job", err)
			if !won {
				t.Fatal("complete did not commit")
			}

			stored, ok, err := f.tasks.ReadTask(ctx, jobID)
			testutil.FailErr(t, "read stored isolated job", err)
			if !ok || stored == nil {
				t.Fatalf("stored job %s missing", jobID)
			}
			_, statErr := os.Stat(branched.WorkspaceRoot)
			assertNoPendingOverlaysForSession(t, ctx, f)
			if !mutated {
				if !os.IsNotExist(statErr) {
					t.Fatalf("unchanged isolated read folder %q still exists: %v", branched.WorkspaceRoot, statErr)
				}
				if stored.MergeStatus != "" {
					t.Fatalf("unchanged read-only merge_status = %q, want empty", stored.MergeStatus)
				}
				if stored.Result == nil || stored.Result.ChangeReport == nil || len(stored.Result.ChangeReport.ChangedPaths) != 0 {
					t.Fatalf("unchanged result change_report = %+v, want empty", stored.Result)
				}
				return
			}

			if statErr != nil {
				t.Fatalf("mutated isolated read folder %q was removed: %v", branched.WorkspaceRoot, statErr)
			}
			if stored.MergeStatus != "" {
				t.Fatalf("mutated read-only merge_status = %q, want empty (never pending)", stored.MergeStatus)
			}
			if stored.Result == nil || stored.Result.ChangeReport == nil || !stored.Result.ChangeReport.WorkspaceDirty {
				t.Fatalf("mutated result change_report = %+v, want dirty report", stored.Result)
			}
			if !slices.Contains(stored.Result.ChangeReport.ChangedPaths, "unexpected.txt") {
				t.Fatalf("mutated changed_paths = %v, want unexpected.txt", stored.Result.ChangeReport.ChangedPaths)
			}
		})
	}
}

func assertNoPendingOverlaysForSession(t *testing.T, ctx context.Context, f *reworkFixture) {
	t.Helper()
	q := db.New(f.sqlDB)
	pendingIDs, err := q.ListPendingWorkerOverlayIDsByParent(ctx, db.ListPendingWorkerOverlayIDsByParentParams{
		ProjectID:       f.sess.ProjectID,
		ParentSessionID: db.NullString(f.sess.ID),
	})
	testutil.FailErr(t, "ListPendingWorkerOverlayIDsByParent", err)
	if len(pendingIDs) != 0 {
		t.Fatalf("pending overlay IDs for parent = %v, want empty", pendingIDs)
	}
}

func TestIsolatedReadOnlyJobWithChangesHasNoOpenResultAcrossTerminalStates(t *testing.T) {
	for _, terminal := range []string{"completed", "failed", "canceled"} {
		t.Run(terminal, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			testutil.FailErr(t, "seed state.txt", os.WriteFile(filepath.Join(f.dir, "state.txt"), []byte("v1\n"), 0o644))
			_, _, sqlQueue := wireIsolatedWorkspaceFixture(t, f.sqlDB, f.records, f.queue, f.tasks)

			jobID, err := f.queue.Enqueue(ctx, api.WorkerTask{
				ParentSessionID: f.sess.ID,
				ProjectID:       f.sess.ProjectID,
				WorkspacePath:   f.dir,
				WorkerFolders:   api.WorkerFolders{IsolatedWorkspace: true},
				AgentType:       orchestration.ProfilePathExplorer,
				Brief:           "isolated read terminal " + terminal,
				Prompt:          "inspect workspace",
				Files:           []string{"**/*"},
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"**/*"}},
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue isolated read job", err)

			claimed, err := f.queue.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       f.sess.ProjectID,
				ClaimedBy:       "isolated-terminal-test",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim isolated read job", err)
			branched, err := sqlQueue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
			testutil.FailErr(t, "claim isolated branch", err)
			branched.ClaimToken = claimed.ClaimToken

			testutil.FailErr(t, "write file in isolated read folder",
				os.WriteFile(filepath.Join(branched.WorkspaceRoot, "unexpected.txt"), []byte("changed\n"), 0o644))

			switch terminal {
			case "completed":
				won, err := f.queue.Complete(ctx, branched, api.WorkerResult{
					Status:           "complete",
					Summary:          "done",
					CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
				})
				testutil.FailErr(t, "Complete", err)
				if !won {
					t.Fatal("Complete did not commit")
				}
			case "failed":
				won, err := f.queue.Fail(ctx, branched, errors.New("boom"))
				testutil.FailErr(t, "Fail", err)
				if !won {
					t.Fatal("Fail did not commit")
				}
			case "canceled":
				err := sqlQueue.Cancel(ctx, branched.ID, &api.WorkerResult{Status: "canceled", Summary: "stopped"})
				testutil.FailErr(t, "Cancel", err)
			}

			if _, statErr := os.Stat(branched.WorkspaceRoot); statErr != nil {
				t.Fatalf("%s isolated read folder %q was removed: %v", terminal, branched.WorkspaceRoot, statErr)
			}
			stored, ok, err := f.tasks.ReadTask(ctx, jobID)
			testutil.FailErr(t, "ReadTask", err)
			if !ok || stored == nil {
				t.Fatalf("stored job %s missing", jobID)
			}
			if stored.MergeStatus == api.WorkerMergeStatusPending {
				t.Fatalf("%s isolated read merge_status = %q, must never be pending", terminal, stored.MergeStatus)
			}
			if terminal == "completed" && stored.MergeStatus != "" {
				t.Fatalf("completed isolated read merge_status = %q, want empty", stored.MergeStatus)
			}
			assertNoPendingOverlaysForSession(t, ctx, f)
		})
	}
}

const singleStageWorkflowYAML = `
id: single-stage-flow
version: 1.0.0
name: Single Stage Flow
topology: single-stage-topo
phases:
  - id: work
    activity_label: Working
    bind_topology_stage: work
    complete_when: topology_stage_complete
    next: review
  - id: review
    activity_label: Reviewing
    complete_when: gates_satisfied
    gates: [plan_stub_valid]
    transitions:
      - id: rework
        label: Rework
        to: work
        actors: [human]
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`

const singleStageTopologyYAML = `
id: single-stage-topo
pattern: pipeline
pipeline:
  stages:
    - name: work
      label: Work
      profile: path-explorer
`

func newSingleStageFixture(t *testing.T) *reworkFixture {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "single-stage.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sessStore := store.NewSQL(sqlDB)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	manifest, err := workflowdef.ParseManifestYAML([]byte(singleStageWorkflowYAML))
	testutil.FailErr(t, "parse single-stage workflow", err)
	manifest = workflowdef.FinalizeManifest(manifest)
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	wfStore := workflowpersistence.New(sqlDB)
	wfMgr := workflow.NewManager(wfStore, sessStore, reg, nil)
	workflowtest.WireBlueprintDeps(wfMgr, dir)
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions registry", err)
	wfMgr.SetConditionRegistry(condReg)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	services.Queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})

	wfUnitID := extpacks.WorkflowUnitIDPrefix + "single-stage-flow"
	topoUnitID := extpacks.TopologyUnitID("single-stage-topo")
	cat := &extpacks.EffectiveCatalog{
		Loaded: map[string]extpacks.UnitEffective{
			wfUnitID: {
				ID: wfUnitID, Kind: extpacks.KindRootForUnitID(wfUnitID), WinnerPackID: "test",
				Content: []byte(singleStageWorkflowYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/single-stage-flow/workflow.yaml"), Content: []byte(singleStageWorkflowYAML)}},
			},
			topoUnitID: {
				ID: topoUnitID, Kind: extpacks.KindRootForUnitID(topoUnitID), WinnerPackID: "test",
				Content: []byte(singleStageTopologyYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/_topologies/single-stage-topo.yaml"), Content: []byte(singleStageTopologyYAML)}},
			},
		},
	}

	return &reworkFixture{
		sqlDB: sqlDB, records: records, queue: services.Queue, tasks: services.Tasks,
		wfMgr: wfMgr, sess: sess, dir: dir, catalog: cat,
	}
}

func TestPipelineRecordsStageFinishedBetweenReadingsAndIsIdempotent(t *testing.T) {
	t.Run("only_stage", func(t *testing.T) {
		ctx := t.Context()
		f := newSingleStageFixture(t)
		run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "single-stage-flow", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "start run", err)

		// Pre-create and settle the single stage before runPipeline reads records.
		rt := workertopology.New(f.records, f.queue, f.tasks)
		rt.Coordination = admissiontest.Allow()
		batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
			SessionID: f.sess.ID, ProjectID: f.sess.ProjectID, WorkspacePath: f.dir,
			Task: "pre-settled", Pattern: orchestration.TopologyPipeline, Status: orchestration.TopologyBatchActive,
			WorkflowID: run.WorkflowID, WorkflowVersion: run.WorkflowVersion, WorkflowRunID: run.ID,
		}, []orchestration.TopologyUnit{{
			ID: "u-work", WorkID: "work", AgentType: "path-explorer", Prompt: "work", Phase: "work", Status: api.LegStatusPending,
		}})
		testutil.FailErr(t, "create batch", err)
		_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[0].ID, api.WorkerResult{
			Status: "complete", Summary: "settled between readings",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
		})
		testutil.FailErr(t, "settle stage before pipeline reading", err)

		orch, _ := f.newOrchestrator(t)
		_, err = orch.Run(ctx, orchestration.RunRequest{
			SessionID: f.sess.ID, WorkflowID: "single-stage-flow", WorkflowVersion: "1.0.0",
			Input: map[string]any{
				"project_id": f.sess.ProjectID, "project_dir": f.dir,
				"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
			},
		})
		testutil.FailErr(t, "run pipeline", err)
		got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run", err)
		if got.CurrentPhase != "review" {
			t.Fatalf("phase = %q, want review", got.CurrentPhase)
		}
		// Recording the same stage a second time changes nothing (same revision and events).
		varsBefore, err := f.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "vars before duplicate record", err)
		var eventsBefore int
		testutil.FailErr(t, "count events before duplicate record", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&eventsBefore))
		testutil.FailErr(t, "duplicate RecordTopologyStages", f.wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"work": "settled between readings"}, map[string][]string{"work": {units[0].ID}}, ""))
		afterDup, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run after duplicate record", err)
		var eventsAfter int
		testutil.FailErr(t, "count events after duplicate record", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&eventsAfter))
		if afterDup.Revision != got.Revision {
			t.Fatalf("duplicate RecordTopologyStages bumped revision %d -> %d", got.Revision, afterDup.Revision)
		}
		if eventsAfter != eventsBefore {
			t.Fatalf("duplicate RecordTopologyStages emitted events %d -> %d", eventsBefore, eventsAfter)
		}
		varsAfter, err := f.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "vars after duplicate record", err)
		if !runstate.TopologyStageComplete(varsBefore, "work") || !runstate.TopologyStageComplete(varsAfter, "work") {
			t.Fatalf("stage complete mark lost across duplicate record: before=%v after=%v", varsBefore, varsAfter)
		}
	})

	for _, settleStage := range []string{"prep", "build"} {
		t.Run("multi_stage_"+settleStage, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start run", err)

			// Settle prep first; for "build", also settle build in SQLite while
			// runPipeline is transitioning between readings.
			rt := workertopology.New(f.records, f.queue, f.tasks)
			rt.Coordination = admissiontest.Allow()
			batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
				SessionID: f.sess.ID, ProjectID: f.sess.ProjectID, WorkspacePath: f.dir,
				Task: "between-readings", Pattern: orchestration.TopologyPipeline, Status: orchestration.TopologyBatchActive,
				WorkflowID: run.WorkflowID, WorkflowVersion: run.WorkflowVersion, WorkflowRunID: run.ID,
			}, []orchestration.TopologyUnit{
				{ID: "u-prep", WorkID: "prep", AgentType: "path-explorer", Prompt: "prep", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-build", WorkID: "build", AgentType: "code-reviewer", Prompt: "build", Phase: "build", Status: api.LegStatusPending},
			})
			testutil.FailErr(t, "create batch", err)
			_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[0].ID, api.WorkerResult{
				Status: "complete", Summary: "prep settled",
				CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
			})
			testutil.FailErr(t, "settle prep", err)
			if settleStage == "build" {
				testutil.FailErr(t, "record prep", f.wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"prep": "prep settled"}, map[string][]string{"prep": {units[0].ID}}, ""))
				_, advErr := f.wfMgr.Phases.TryAutoAdvance(ctx, run.ID)
				testutil.FailErr(t, "advance to build", advErr)
				_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[1].ID, api.WorkerResult{
					Status: "complete", Summary: "build settled",
					CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
				})
				testutil.FailErr(t, "settle build", err)
			}

			orch, _ := f.newOrchestrator(t)
			_, err = orch.Run(ctx, orchestration.RunRequest{
				SessionID: f.sess.ID, WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
				Input: map[string]any{
					"project_id": f.sess.ProjectID, "project_dir": f.dir,
					"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
				},
			})
			testutil.FailErr(t, "run pipeline", err)
			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run", err)
			if got.CurrentPhase != "review" {
				t.Fatalf("phase = %q, want review", got.CurrentPhase)
			}
		})
	}
}

func TestPipelineReentersPhaseDuringLastWave(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single_stage"
		if multi {
			name = "multi_stage"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var f *reworkFixture
			wfID := "single-stage-flow"
			targetStage := "work"
			if multi {
				f = newReworkFixture(t)
				wfID = "rework-flow"
				targetStage = "build"
			} else {
				f = newSingleStageFixture(t)
			}
			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: wfID, WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start run", err)

			rt := workertopology.New(f.records, f.queue, f.tasks)

			rt.Coordination = admissiontest.Allow()
			var mu sync.Mutex
			dispatches := map[string]int{}
			reworkedOnce := false
			w := &reworkWorkers{
				TopologyWorkers: rt,
				onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
					u, uErr := rt.GetUnit(dCtx, batchID, unitID)
					if uErr != nil {
						return nil, uErr
					}
					mu.Lock()
					dispatches[u.WorkID]++
					shouldRework := !reworkedOnce && u.WorkID == targetStage
					if shouldRework {
						reworkedOnce = true
					}
					mu.Unlock()
					settled, sErr := workertopologytest.DispatchAndSettle(dCtx, rt, f.queue, f.tasks, batchID, unitID, api.WorkerResult{
						Status: "complete", Summary: "done:" + u.WorkID,
						CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
					})
					if sErr != nil {
						return nil, sErr
					}
					if shouldRework {
						// Record and advance to review, then immediately fire rework
						// while the last wave is still returning so the old worker is
						// superseded before runPipeline checks completion.
						testutil.FailErr(t, "record before rework", f.wfMgr.Phases.RecordTopologyStages(dCtx, run.ID, map[string]string{targetStage: "first"}, map[string][]string{targetStage: {unitID}}, ""))
						_, advErr := f.wfMgr.Phases.TryAutoAdvance(dCtx, run.ID)
						testutil.FailErr(t, "advance to review", advErr)
						_, rwErr := f.wfMgr.Phases.FireTransition(dCtx, run.ID, "rework", "human")
						testutil.FailErr(t, "fire rework during last wave", rwErr)
					}
					return settled, nil
				},
			}
			agentReg := orchestration.NewMemoryAgentRegistry()
			testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: w,
				Agents:  agentReg,
				Catalog: func() (*extpacks.EffectiveCatalog, error) { return f.catalog, nil },
				Workflows: &orchestration.WorkflowRunLifecycle{
					Runs: f.wfMgr.Store.Runs, Starts: f.wfMgr.Starts,
					Controls: f.wfMgr.Controls, Policy: f.wfMgr.Policy, Topology: f.wfMgr.Phases,
				},
			})

			req := orchestration.RunRequest{
				SessionID: f.sess.ID, WorkflowID: wfID, WorkflowVersion: "1.0.0",
				Input: map[string]any{
					"project_id": f.sess.ProjectID, "project_dir": f.dir,
					"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
				},
			}
			_, err = orch.Run(ctx, req)
			if !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
				t.Fatalf("first run err = %v, want ErrTopologyUnitNotFound", err)
			}
			mid, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run after superseded exit", err)
			if mid.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("run status after superseded exit = %q, want running", mid.Status)
			}
			_, err = orch.Run(ctx, req)
			testutil.FailErr(t, "run new visit after superseded exit", err)

			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get final run", err)
			if got.CurrentPhase != "review" {
				t.Fatalf("final phase = %q, want review", got.CurrentPhase)
			}
			if dispatches[targetStage] != 2 {
				t.Fatalf("stage %q dispatched %d times, want 2 (initial + reworked)", targetStage, dispatches[targetStage])
			}
		})
	}
}
