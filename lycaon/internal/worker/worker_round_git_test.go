package worker_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every round of a worker commits in the worker's one folder, reached as the worker's tools reach it:
// from the admitted round, the claimed folder and the context its tools are given.
func TestEveryRoundOfAWorkerCommitsInItsFolder(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	gittest.InitCommit(t, dir, "initial")
	gittest.Run(t, dir, "config", "user.name", "Person")
	gittest.Run(t, dir, "config", "user.email", "person@example.com")
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)

	services := worker.NewSQLServices(sqlDB, 4)
	q := services.Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	branches := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(privateGit)
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	q.Branches.SetWorkerLanes(&worker.WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(services.Tasks)})
	workspaces := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return testutil.CompleteBranchWorkspace{}, nil })
	t.Cleanup(workspaces.Close)
	workspaces.SetTasks(services.Tasks)
	workspaces.SetBranches(q.Branches)

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	child := &api.Session{ID: "child", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: dir, WorkspaceRootID: "root-id"}
	mutations := native.GitMutations{Git: git.NewManagerAt(t.TempDir()), PrivateGit: privateGit, Boundary: sandbox.NewBoundary(
		sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: "implementer", Tools: map[string]bool{"write": true, "git_commit": true}}})}

	commitInRound := func(jobID string, admit func() error) {
		t.Helper()
		_, err := q.Enqueue(t.Context(), api.WorkerTask{ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "fix main.go", Brief: "fix main.go",
		})
		testutil.FailErr(t, "enqueue "+jobID, err)
		testutil.FailErr(t, "admit "+jobID, admit())
		claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+jobID, err)
		var tc tools.ToolContext
		tc.Identity.WorkerJobID, tc.Identity.SessionID, tc.Identity.Agent = jobID, "child", "implementer"
		tc.Source.ActiveRootID = "root-id"
		tc, err = workspaces.Enrich(t.Context(), child, tc)
		testutil.FailErr(t, "tool context of "+jobID, err)
		testutil.FailErr(t, "write in "+jobID, os.WriteFile(filepath.Join(tc.Source.WorkerBranchRoot, jobID+".txt"), []byte(jobID+"\n"), 0o644))
		_, finish, managed, err := privategit.PrepareManagerViewOperation(t.Context(), privateGit, tc.Source.WorkerBranchRoot, filepath.Base(tc.Source.WorkerBranchRoot))
		if err != nil || !managed {
			t.Fatalf("prepare the folder of %s: managed=%t err=%v", jobID, managed, err)
		}
		_, _, commitErr := mutations.Commit(t.Context(), tc, native.GitCommitRequest{Message: jobID, Paths: []string{jobID + ".txt"}})
		testutil.FailErr(t, "keep the commit of "+jobID, finish())
		if commitErr != nil {
			t.Fatalf("commit of %s in %s: %v", jobID, tc.Source.WorkerBranchRoot, commitErr)
		}
		if got := gittest.Run(t, tc.Source.WorkerBranchRoot, "show", "HEAD:"+jobID+".txt"); got != jobID+"\n" {
			t.Fatalf("commit of %s holds %q", jobID, got)
		}
		won, err := q.Fail(t.Context(), claimed, os.ErrDeadlineExceeded)
		if err != nil || !won {
			t.Fatalf("end %s: won=%v err=%v", jobID, won, err)
		}
		testutil.FailErr(t, "deliver "+jobID, q.MarkOutcomeDelivered(t.Context(), jobID))
	}
	commitInRound("job-1", func() error {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
		return err
	})
	commitInRound("job-2", func() error {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-2"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", ExecutionTarget: "local", Instruction: "go on"})
		return err
	})
	// Verify round 2 retained round 1's commit in the worker's private Git history.
	var tc tools.ToolContext
	tc.Identity.WorkerJobID, tc.Identity.SessionID, tc.Identity.Agent = "job-2", "child", "implementer"
	tc.Source.ActiveRootID = "root-id"
	tc, err = workspaces.Enrich(t.Context(), child, tc)
	testutil.FailErr(t, "enrich job-2 for history check", err)
	if got := gittest.Run(t, tc.Source.WorkerBranchRoot, "show", "HEAD~1:job-1.txt"); got != "job-1\n" {
		t.Fatalf("round 1 commit missing from private history: HEAD~1:job-1.txt = %q", got)
	}
}
