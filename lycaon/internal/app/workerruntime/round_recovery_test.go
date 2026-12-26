package workerruntime

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *engineFixture) claimMountedRound() *api.WorkerTask {
	t := f.t
	t.Helper()
	ctx := t.Context()
	f.bindWorkspace(mountedSelector())
	q, records := f.engine.Queue, f.engine.Records
	q.Branches.SetWorkerLanes(&worker.WorkerLanes{
		Lanes: workerlane.New(f.engine.Workspace, records), Records: records, State: workerlane.NewM14State(q),
	})
	const session = "round-parent"
	testdbseed.InsertSession(t, f.database, session, testdbseed.DefaultProjectID)
	actor := workerrecords.Actor{SessionID: session, Role: workerrecords.RoleCoordinator, PrincipalID: session}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	id, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: session, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "start"}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	next, err := q.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round", err)
	task, err := q.Branches.ClaimWorkerBranch(ctx, next.ID)
	testutil.FailErr(t, "claim folder", err)
	f.recordConnection(task)
	return task
}

func TestRestartSettlesMountedRoundByItsRecordedFolder(t *testing.T) {
	for _, alive := range []bool{false, true} {
		name := "lost mount"
		if alive {
			name = "unresolved connection"
		}
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedRound()
			other, err := f.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
				ProjectID: task.ProjectID, AgentType: "implementer", Prompt: "Read notes", Brief: "Read notes",
			})
			testutil.FailErr(t, "enqueue independent job", err)
			view := f.liveView(task.WorkspaceRoot)
			branch := string(enginepaths.BranchNameOf(task.WorkspaceRoot))
			mutate(t, view, "only-copy\n")
			if alive {
				f.script.set(adapter.ConnectionServerAlive)
			}
			engine := f.boot()
			testutil.FailErr(t, "recover after restart", engine.RecoverWorkerViews(t.Context()))
			jobs := db.New(f.database)
			unrelated, err := jobs.GetWorkerJob(t.Context(), other)
			testutil.FailErr(t, "read unrelated job", err)
			if unrelated.CancelRequestedAt.Valid || unrelated.Status != string(api.WorkerStatusPending) {
				t.Fatal("recovery disturbed a job without a folder")
			}
			row, err := jobs.GetWorkerJob(t.Context(), task.ID)
			testutil.FailErr(t, "read recovered job", err)
			if alive {
				idents, err := engine.Recovery.ListMountIdentities(branch)
				testutil.FailErr(t, "read remaining mounts", err)
				if len(idents) != 1 || len(unresolvedClaims(t, engine, branch)) != 1 {
					t.Fatal("lost custody of a live mount")
				}
				f.checkHeldRound(task, other)
				return
			}
			records, err := engine.Recovery.ListInterruptedRecords(branch)
			testutil.FailErr(t, "read interrupted changes", err)
			if len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "only-copy\n") {
				t.Errorf("missing interrupted work: %+v", records)
			}
			if row.Status != string(api.WorkerStatusFailed) {
				t.Fatalf("round without a checkpoint still %s", row.Status)
			}
		})
	}
}

func (f *engineFixture) checkHeldRound(task *api.WorkerTask, other string) {
	t := f.t
	t.Helper()
	ctx := t.Context()
	q := f.engine.Queue
	if _, held := workspace.BranchHeld(task.WorkspaceRoot); !held {
		t.Fatal("unresolved mount is not held")
	}
	_, err := f.database.ExecContext(ctx, `UPDATE worker_jobs SET lease_expires_at = '2001-01-01T00:00:00Z' WHERE id = ?`, task.ID)
	testutil.FailErr(t, "expire old claim", err)
	_, err = q.RecoverExpiredClaims(ctx)
	testutil.FailErr(t, "recover expired claim", err)
	req := worker.ClaimRequest{ProjectID: task.ProjectID, ClaimedBy: "next", ExecutionTarget: api.ExecutionTargetLocal}
	next, err := q.ClaimNext(ctx, req)
	testutil.FailErr(t, "claim independent job", err)
	if next.ID != other {
		t.Fatalf("claimed %s while mount unresolved", next.ID)
	}
	if _, err := q.ClaimNext(ctx, req); !errors.Is(err, worker.ErrNoPendingJobs) {
		t.Fatalf("claim while mount unresolved: %v", err)
	}
	f.script.set(adapter.ConnectionDetached)
	_, err = workspace.RecoverHeldBranches(ctx)
	testutil.FailErr(t, "settle detached mount", err)
	if _, held := workspace.BranchHeld(task.WorkspaceRoot); held {
		t.Fatal("still held after detaching")
	}
	records, err := f.engine.Recovery.ListInterruptedRecords(string(enginepaths.BranchNameOf(task.WorkspaceRoot)))
	testutil.FailErr(t, "read preserved changes after detaching", err)
	if len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "only-copy\n") {
		t.Errorf("missing interrupted work after detaching: %+v", records)
	}
	next, err = q.ClaimNext(ctx, req)
	if errors.Is(err, worker.ErrNoPendingJobs) {
		return
	}
	testutil.FailErr(t, "claim after detaching", err)
	bound, err := q.Branches.ClaimWorkerBranch(ctx, next.ID)
	if err == nil && !workspace.BranchTreePresent(bound.WorkspaceRoot) {
		t.Fatalf("job %s received an absent folder after detaching", next.ID)
	}
}

func TestRestartBetweenMountAndJobSettlement(t *testing.T) {
	for _, saved := range []bool{false, true} {
		name := "unpublished"
		if saved {
			name = "checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			task := f.claimMountedRound()
			view := f.liveView(task.WorkspaceRoot)
			if saved {
				mutate(t, view, "published\n")
				handled, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
				testutil.FailErr(t, "publish round", err)
				if !handled {
					t.Fatal("round did not publish a checkpoint")
				}
			}
			mutate(t, view, "interrupted\n")
			// The first process settles the mount and dies before touching the job.
			reports, err := f.boot().Workspace.RecoverWorkerViews(ctx, nil)
			testutil.FailErr(t, "settle mount", err)
			if len(reports) != 1 || !reports[0].HadRuntime || !reports[0].Deletable() {
				t.Fatalf("mount not settled: %+v", reports)
			}
			engine := f.boot()
			testutil.FailErr(t, "restart", engine.RecoverWorkerViews(ctx))
			records, err := engine.Recovery.ListInterruptedRecords(string(enginepaths.BranchNameOf(task.WorkspaceRoot)))
			testutil.FailErr(t, "read interrupted changes", err)
			if len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "interrupted\n") {
				t.Fatalf("missing interrupted work: %+v", records)
			}
			row, err := db.New(f.database).GetWorkerJob(ctx, task.ID)
			testutil.FailErr(t, "read round", err)
			if !saved && row.Status == string(api.WorkerStatusFailed) {
				return
			}
			bound, err := engine.Queue.Branches.ClaimWorkerBranch(ctx, task.ID)
			if !saved {
				var loss *worker.ViewRecoveryError
				if !errors.As(err, &loss) || loss.Reason != recovery.ReasonNoCheckpoint {
					t.Fatalf("claim after lost mount = %v, want no checkpoint", err)
				}
				return
			}
			testutil.FailErr(t, "resume round", err)
			if row.Status != string(api.WorkerStatusRunning) || !workspace.BranchTreePresent(bound.WorkspaceRoot) {
				t.Fatalf("round %s does not have a complete folder", row.Status)
			}
			if got := f.readBranch(bound.WorkspaceRoot, "app.txt"); got != "published\n" {
				t.Fatalf("resumed work = %q", got)
			}
		})
	}
}
