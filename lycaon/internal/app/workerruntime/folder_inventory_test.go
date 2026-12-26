package workerruntime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRestartAccountsForEntireWorkerFolder(t *testing.T) {
	for _, kind := range []adapter.PreparationKind{adapter.PreparationMounted, adapter.PreparationMaterialized} {
		t.Run(string(kind), func(t *testing.T) { checkFolderInventory(t, kind) })
	}
}

func checkFolderInventory(t *testing.T, kind adapter.PreparationKind) {
	t.Helper()
	for _, multiple := range []bool{false, true} {
		for _, name := range []string{"", "beside", ".git/config", "nested/.paintedwolf/file", "nested/.git/HEAD"} {
			label := "single"
			if multiple {
				label = "multiple"
			}
			t.Run(label+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "inventory.db")
				testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
				data := testbaseline.DataDir(t, database)
				root, project := enginepaths.WorkerBranchesRootUnder(data), t.TempDir()
				engine := New(database, nil, worker.WorkersConfig{})
				engine.BranchRoot = root
				id, err := engine.Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: "parent", AgentType: "implementer", Prompt: "Edit", Brief: "Edit", ExecutionTarget: api.ExecutionTargetLocal,
					WorkspacePath: project, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
				})
				testutil.FailErr(t, "enqueue", err)
				dir := enginepaths.JobBranchDir(root, project, id)
				roots := []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: project, IsPrimary: true}}
				base := dir
				testutil.FailErr(t, "make branch", os.MkdirAll(dir, 0o755))
				if multiple {
					roots = append(roots, workspace.JobMetaRoot{ID: "other", Label: "other", Path: t.TempDir()})
					for _, r := range roots {
						child, err := projectroot.BranchDirForID(r.ID)
						testutil.FailErr(t, "map root", err)
						testutil.FailErr(t, "make root", os.MkdirAll(filepath.Join(dir, child), 0o755))
						if r.IsPrimary && name != "beside" {
							base = filepath.Join(dir, child)
						}
					}
				}
				testutil.FailErr(t, "save layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(dir), workspace.JobMeta{SnapshotComplete: true, Roots: roots, JobMetaPreparation: workspace.JobMetaPreparation{PreparationKind: kind}}))
				path := filepath.Join(base, name)
				if name != "" {
					testutil.FailErr(t, "make parent", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "write edit", os.WriteFile(path, []byte(id), 0o600))
				}
				rel, err := filepath.Rel(data, dir)
				testutil.FailErr(t, "relative folder", err)
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = 'orphaned', workspace_relpath = ? WHERE id = ?`, rel, id)
				testutil.FailErr(t, "end job", err)
				_, err = engine.ReconcileWorkerSandboxes(ctx, []string{project})
				testutil.FailErr(t, "restart", err)
				got, err := os.ReadFile(path)
				if name == "" && !errors.Is(err, os.ErrNotExist) || name != "" && (err != nil || string(got) != id) {
					t.Fatalf("after restart %q holds %q (%v), job %s", path, got, err, id)
				}
			})
		}
	}
}

func TestHistoricalRoundsDoNotOwnClosedWorkerFolders(t *testing.T) {
	for _, role := range []string{"write", "review"} {
		for _, edit := range []string{"clean", "unpublished", "unreadable"} {
			t.Run(role+"/"+edit, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "lane.db")
				testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
				data := testbaseline.DataDir(t, database)
				root, project := enginepaths.WorkerBranchesRootUnder(data), t.TempDir()
				engine := New(database, nil, worker.WorkersConfig{})
				actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
				spec := workerrecords.WorkerSpec{Name: "editor", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite}
				mode := api.TaskScopeModeWrite
				var status any = "aborted"
				round := workerrecords.RoundSpec{ExecutionTarget: "local"}
				if role == "review" {
					mode, spec.ScopeMode, status = api.TaskScopeModeRead, workerrecords.ScopeRead, nil
					subject, err := json.Marshal(workerrecords.ReviewSubject{ResultID: "result", WorkerID: "author", JobID: "prior", CheckpointID: "checkpoint"})
					testutil.FailErr(t, "encode review", err)
					round.ReviewSubject = subject
				}
				w, err := engine.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, spec)
				testutil.FailErr(t, "create", err)
				id, err := engine.Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: "parent", AgentType: spec.AgentType, Prompt: "Inspect", Brief: "Inspect", ExecutionTarget: api.ExecutionTargetLocal,
					WorkspacePath: project, Scope: &api.TaskScope{Mode: mode},
				})
				testutil.FailErr(t, "enqueue", err)
				round.JobID = id
				_, err = engine.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit"}, w.WorkerID, round)
				testutil.FailErr(t, "admit", err)
				dir := enginepaths.JobBranchDir(root, project, "lane")
				testutil.FailErr(t, "make workspace", os.MkdirAll(dir, 0o755))
				testbaseline.RecordBranch(t, "root", project, dir)
				_, err = engine.Records.RecordPreparation(ctx, actor, workerrecords.Op{ID: "prepare"}, w.WorkerID, workerrecords.Preparation{PreparationRef: dir, BindingGeneration: 1})
				testutil.FailErr(t, "prepare", err)
				base, err := workspacebaseline.ID(testbaseline.Durable(t, "root", database, id, dir))
				testutil.FailErr(t, "baseline", err)
				rel, err := filepath.Rel(data, dir)
				testutil.FailErr(t, "relative workspace", err)
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = ?, workspace_relpath = ?, workspace_baseline_id = ? WHERE id = ?`, status, rel, base, id)
				testutil.FailErr(t, "end job", err)
				n, err := db.New(database).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{JobID: id, SettledAt: db.NullString(time.Now().UTC().Format(time.RFC3339Nano))})
				if err != nil || n != 1 {
					t.Fatalf("settle %d: %v", n, err)
				}
				if edit == "unpublished" {
					testutil.FailErr(t, "write edit", os.WriteFile(filepath.Join(dir, "edit"), []byte(id), 0o600))
				}
				if edit == "unreadable" {
					meta := filepath.Join(enginepaths.MetaDirForBranchRoot(dir), "state.json")
					testutil.FailErr(t, "disconnect record", os.Rename(meta, meta+".offline"))
				}
				for start := range 3 {
					if start == 1 {
						_, err := engine.Records.Close(ctx, actor, workerrecords.Op{ID: "close"}, w.WorkerID, "finished")
						testutil.FailErr(t, "close", err)
					}
					fresh := New(database, nil, worker.WorkersConfig{})
					fresh.BranchRoot = root
					fresh.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
					fresh.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{Records: fresh.Records, Lanes: workerlane.New(fresh.Workspace, fresh.Records)})
					_, err := fresh.ReconcileWorkerSandboxes(ctx, []string{project})
					testutil.FailErr(t, "restart", err)
					_, err = os.Stat(dir)
					keep := start == 0 || edit != "clean"
					if keep && err != nil || !keep && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("start %d keep=%v: %v", start, keep, err)
					}
					if edit == "unpublished" {
						got, err := os.ReadFile(filepath.Join(dir, "edit"))
						if err != nil || string(got) != id {
							t.Fatalf("start %d edit %q: %v", start, got, err)
						}
					}
				}
			})
		}
	}
}
