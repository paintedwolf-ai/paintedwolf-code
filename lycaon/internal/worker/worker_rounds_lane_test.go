package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A write worker's rounds run in one lane: what a round left there, landed
// or not, is still there when the worker is sent back, and a job that runs no
// worker round keeps its own branch.
func TestWorkerRoundsShareTheirLaneThroughTheClaimPath(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)

	q := NewSQLServices(sqlDB, 4).Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)})

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)

	enqueue := func(id string) {
		t.Helper()
		_, err := q.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "fix main.go", Brief: "fix main.go",
		})
		testutil.FailErr(t, "enqueue "+id, err)
	}
	claim := func(id string) *api.WorkerTask {
		t.Helper()
		claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+id, err)
		if claimed == nil || claimed.ID != id {
			t.Fatalf("claimed %+v, want %s", claimed, id)
		}
		branch, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
		testutil.FailErr(t, "branch "+id, err)
		branch.ClaimToken = claimed.ClaimToken
		return branch
	}

	enqueue("job-1")
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round 1", err)
	first := claim("job-1")
	testutil.FailErr(t, "leave notes", os.WriteFile(filepath.Join(first.WorkspaceRoot, "notes.txt"), []byte("found the encoder\n"), 0o644))
	won, err := q.Fail(t.Context(), first, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail round 1: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-1 delivered", q.MarkOutcomeDelivered(t.Context(), "job-1"))
	if _, err := os.Stat(filepath.Join(first.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("a failed round destroyed its worker's lane: %v", err)
	}

	enqueue("job-2")
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-2"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "finish the fix"})
	testutil.FailErr(t, "start round 2", err)
	second := claim("job-2")
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("round 2 moved the lane: %s -> %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	if _, err := os.Stat(filepath.Join(second.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("round 2 lost what round 1 left: %v", err)
	}

	enqueue("job-solo")
	solo := claim("job-solo")
	if solo.WorkspaceRoot == first.WorkspaceRoot {
		t.Fatal("a job outside any worker round took the worker's lane")
	}
}

func WriteNChanges(t *testing.T, root string, prefix string, n int) {
	t.Helper()
	for i := range n {
		name := fmt.Sprintf("%s-%02d.txt", prefix, i)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("content-%s-%d\n", prefix, i)), 0o644))
	}
}

func TestI6ClaimRefusesMutationOnNonENOENTInvalidationFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	f := NewLayeredWorkerFixture(t, nil)
	task := f.Claim(t)
	completed := f.CompleteWithChange(t, task, func() {
		WriteNChanges(t, task.WorkspaceRoot, "inval-claim", 2)
	})
	_, _, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP {
		t.Fatal("expected published checkpoint")
	}

	markDir := filepath.Join(filepath.Dir(session.CheckpointStoreDirForTask(completed)), "workspace-marks")
	testutil.FailErr(t, "chmod mark dir read-only", os.Chmod(markDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(markDir, 0o700) })

	if _, err := f.Queue.Branches.ClaimWorkerBranch(t.Context(), completed.ID); !errors.Is(err, ErrWorkerBranchClaimFailed) {
		t.Fatalf("ClaimWorkerBranch error = %v, want ErrWorkerBranchClaimFailed", err)
	}

	// Restore mark dir perms: claim succeeds.
	testutil.FailErr(t, "restore mark dir perms", os.Chmod(markDir, 0o700))
	if _, err := f.Queue.Branches.ClaimWorkerBranch(t.Context(), completed.ID); err != nil {
		t.Fatalf("ClaimWorkerBranch after restoring perms: %v", err)
	}
}
