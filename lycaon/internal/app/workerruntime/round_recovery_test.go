package workerruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
				if !row.CancelRequestedAt.Valid || row.Status != string(api.WorkerStatusRunning) {
					t.Fatalf("unresolved round status %s, stop requested %v", row.Status, row.CancelRequestedAt.Valid)
				}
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
