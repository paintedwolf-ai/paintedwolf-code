package gitcmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordedRoots keeps the roots in which Git's history is recorded.
type recordedRoots struct{ paths []string }

func (r *recordedRoots) GitMutationContext(ctx context.Context, _ string, roots []sourceledger.RootSpec, _ sourceledger.Contributor) context.Context {
	for _, root := range roots {
		r.paths = append(r.paths, root.Path)
	}
	return ctx
}

// newSecondRoundHarness stands in the folder of a worker's second round, with the
// tool context that the round's job gets.
func newSecondRoundHarness(t *testing.T) *harness {
	t.Helper()
	h := newUninitializedHarness(t)
	source := h.root
	h.write("main.go", "package main\n")
	gittest.InitCommit(t, source, "initial")

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "r1", source)
	testdbseed.InsertSession(t, sqlDB, "coordinator", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child", "coordinator")
	branches := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	manager := workspace.NewManager(branches, adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()), workspace.Filesystem{}).WithPrivateGit(privateGit)
	services := worker.NewSQLServices(sqlDB, 4)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	queue.Branches.SetWorkerLanes(&worker.WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(services.Tasks)})
	service := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return testutil.CompleteBranchWorkspace{}, nil })
	t.Cleanup(service.Close)
	service.SetBranches(queue.Branches)

	actor := workerrecords.Actor{SessionID: "coordinator", Role: workerrecords.RoleCoordinator, PrincipalID: "coordinator"}
	created, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	for round := range 2 {
		job, err := queue.Enqueue(t.Context(), api.WorkerTask{
			ProjectID: testdbseed.DefaultProjectID, WorkspacePath: source, WorkspaceRootID: "r1", ParentSessionID: "coordinator", ChildSessionID: "child",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, AgentType: "implementer", Prompt: "Change main.go", Brief: "Change main.go",
		})
		testutil.FailErr(t, "enqueue", err)
		_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: fmt.Sprintf("round-%d", round)}, created.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		tc := h.tc
		tc.Identity.WorkerJobID, tc.Identity.SessionID, tc.Identity.ParentSessionID = job, "child", "coordinator"
		tc.Source.ActiveRootID = "r1"
		tc, err = service.EnsureBranch(t.Context(), tc)
		testutil.FailErr(t, "enter the folder", err)
		if round == 0 {
			if won, err := queue.Fail(t.Context(), claimed, os.ErrDeadlineExceeded); err != nil || !won {
				t.Fatalf("end the first round: won %t, error %v", won, err)
			}
			testutil.FailErr(t, "deliver the first round", queue.MarkOutcomeDelivered(t.Context(), job))
			continue
		}
		h.tc, h.root = tc, tc.Source.WorkerBranchRoot
	}
	h.owners.PrivateGit = privateGit
	h.paths, err = projectpaths.NewProgramPaths(t.Context(), h.owners.Boundary, h.tc, "")
	testutil.FailErr(t, "worker program paths", err)
	return h
}

// Every way to Git that a worker has reaches the private repository of its folder,
// also in a later round, when neither the folder nor the repository has the job's name.
func TestEveryGitToolReachesTheRepositoryOfALaterRound(t *testing.T) {
	for name, use := range map[string]func(*testing.T, *harness, native.GitMutations) error{
		"operation": func(t *testing.T, h *harness, mutations native.GitMutations) error {
			_, err := mutations.Operate(t.Context(), h.tc, git.OperationRequest{Kind: "checkout", Branch: "feature", Create: true})
			return err
		},
		"commit": func(t *testing.T, h *harness, mutations native.GitMutations) error {
			_, _, err := mutations.Commit(t.Context(), h.tc, native.GitCommitRequest{Message: "change", Paths: []string{"main.go"}, IdentityName: "Test", IdentityEmail: "test@example.com"})
			return err
		},
		"restore": func(t *testing.T, h *harness, mutations native.GitMutations) error {
			_, err := mutations.Restore(t.Context(), h.tc, git.GitRestoreOpts{Paths: []string{"main.go"}})
			return err
		},
		"command": func(_ *testing.T, h *harness, _ native.GitMutations) error {
			return h.exec("git", "status").err
		},
		"history": func(t *testing.T, h *harness, _ native.GitMutations) error {
			recorded := &recordedRoots{}
			h.tc.Source.GitMutations = recorded
			if _, err := tools.GitHistoryContext(t.Context(), h.tc, h.root); err != nil {
				return err
			}
			if !slices.Contains(recorded.paths, h.root) {
				t.Errorf("history is recorded in %v, not in the worker's folder %s", recorded.paths, h.root)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSecondRoundHarness(t)
			h.write("main.go", "package main // changed\n")
			view, finish, err := tools.PrepareGitView(t.Context(), h.tc, h.owners.PrivateGit)
			testutil.FailErr(t, "open the repository of the folder", err)
			if err := use(t, h, native.GitMutations{Git: h.owners.Git, Boundary: h.owners.Boundary, View: view}); err != nil {
				t.Errorf("a worker in its second round: %v", err)
			}
			testutil.FailErr(t, "keep what Git wrote", finish())
		})
	}
}
