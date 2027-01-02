package workerruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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

type stopAfterRelease struct{ *workspace.Manager }

func (m stopAfterRelease) DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error {
	release := binding.ReleaseReference
	binding.ReleaseReference = func(held workspace.HeldFolder, proof *recovery.WorkingProof) (bool, error) {
		last, err := release(held, proof)
		if err != nil || !last {
			return last, err
		}
		return false, errors.New("stop after commit")
	}
	return m.Manager.DestroyWorkerWorkspace(ctx, binding)
}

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
				coord, err := newWorkerRecovery(data, nil)
				testutil.FailErr(t, "open recovery", err)
				engine.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithRecovery(coord)
				engine.Queue.Branches.SetWorkerWorkspaceManager(engine.Workspace)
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
				testutil.FailErr(t, "save layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(dir), workspace.JobMeta{SnapshotComplete: true, Roots: roots, JobMetaPreparation: workspace.JobMetaPreparation{PreparationKind: kind}, JobMetaLineage: workspace.JobMetaLineage{ViewID: id}}))
				if kind == adapter.PreparationMounted {
					backing := filepath.Join(enginepaths.MetaDirForBranchRoot(dir), enginepaths.WorkerBacking.Name())
					var specs []layeredfs.RootSpec
					for _, source := range roots {
						specs = append(specs, layeredfs.RootSpec{ID: source.ID, Label: source.Label, TrunkPath: source.Path, IsPrimary: source.IsPrimary})
					}
					core, err := layeredfs.New(layeredfs.Config{ViewID: id, BackingDir: backing, Roots: specs})
					testutil.FailErr(t, "prepare mount", err)
					testutil.FailErr(t, "disconnect mount", core.ReleaseView())
					testutil.FailErr(t, "record idle mount", coord.AdoptRecordedView(recovery.RecordedView{
						WorkerID: id, ViewID: id, ProjectID: testdbseed.DefaultProjectID, AdapterID: adapter.AdapterFUSELinux,
						Mounted: true, MountPaths: []string{dir}, RuntimeViewDir: t.TempDir(), BackingDir: backing,
					}))
				}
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
					fresh.Queue.Branches.SetWorkerWorkspaceManager(fresh.Workspace)
					fresh.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{Records: fresh.Records, Lanes: workerlane.New(fresh.Workspace, fresh.Records)})
					_, err := fresh.ReconcileWorkerSandboxes(ctx, []string{project})
					testutil.FailErr(t, "restart", err)
					_, err = os.Stat(dir)
					// Neither an aborted job without a report nor an unverified
					// review subject proves the folder safe to surrender.
					if err != nil {
						t.Fatalf("start %d lost folder without proof: %v", start, err)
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

func TestRestartRechecksFilesAfterRelease(t *testing.T) {
	for _, change := range []string{"unchanged", "add", "replace", "mode", "link", "finder", "empty directory", "new folder"} {
		for _, attached := range []bool{true, false} {
			route := "attached"
			if !attached {
				route = "detached"
			}
			t.Run(route+"/"+change, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "released.db")
				testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
				data := testbaseline.DataDir(t, database)
				root, project := enginepaths.WorkerBranchesRootUnder(data), t.TempDir()
				engine := New(database, nil, worker.WorkersConfig{})
				id, err := engine.Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: "parent", AgentType: "implementer", Prompt: "Edit", Brief: "Edit", ExecutionTarget: api.ExecutionTargetLocal,
					WorkspacePath: project, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
				})
				testutil.FailErr(t, "enqueue", err)
				dir := enginepaths.JobBranchDir(root, project, id)
				testutil.FailErr(t, "create", os.MkdirAll(dir, 0o750))
				testbaseline.RecordBranch(t, "root", project, dir)
				path := filepath.Join(dir, "saved")
				testutil.FailErr(t, "write project copy", os.WriteFile(path, []byte(id), 0o600))
				base, err := workspacebaseline.ID(testbaseline.Durable(t, "root", database, id, dir))
				testutil.FailErr(t, "baseline", err)
				rel, err := filepath.Rel(data, dir)
				testutil.FailErr(t, "relative workspace", err)
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = 'rejected', workspace_relpath = ?, workspace_baseline_id = ? WHERE id = ?`, rel, base, id)
				testutil.FailErr(t, "end job", err)
				engine.Queue.Branches.SetWorkerWorkspaceManager(stopAfterRelease{workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})})
				_, releaseErr := engine.Queue.Branches.ReleaseDisposedBranches(ctx)
				testutil.FailErr(t, "release reference", releaseErr)
				task, found, err := engine.Tasks.ReadTask(ctx, id)
				if err != nil || !found || task.WorkspaceRoot != "" {
					t.Fatalf("job still owns workspace: %+v (%v)", task, err)
				}
				keep := true
				switch change {
				case "add", "replace":
					if change == "add" {
						path = filepath.Join(dir, "later")
					}
					testutil.FailErr(t, "late edit", os.WriteFile(path, []byte("later"), 0o600))
				case "mode":
					testutil.FailErr(t, "change mode", os.Chmod(path, 0o700))
				case "link":
					testutil.FailErr(t, "link", os.Symlink("missing", filepath.Join(dir, "link")))
				case "new folder":
					testutil.FailErr(t, "move released folder", os.Rename(dir, filepath.Join(data, "previous")))
					testutil.FailErr(t, "new folder", os.Mkdir(dir, 0o750))
					testutil.FailErr(t, "same bytes", os.WriteFile(path, []byte(id), 0o600))
				case "finder":
					testutil.FailErr(t, "Finder metadata", os.WriteFile(filepath.Join(dir, ".DS_Store"), nil, 0o600))
					keep = false
				case "empty directory":
					testutil.FailErr(t, "empty directory", os.Mkdir(filepath.Join(dir, "empty"), 0o700))
				case "unchanged":
					keep = false
				}
				want, err := os.ReadFile(path)
				testutil.FailErr(t, "read before restart", err)
				var roots []string
				if attached {
					roots = []string{project}
				}
				for start := range 2 {
					fresh := New(database, nil, worker.WorkersConfig{})
					fresh.BranchRoot = root
					_, err = fresh.ReconcileWorkerSandboxes(ctx, roots)
					if keep != errors.Is(err, workspace.ErrBranchRetained) || !keep && err != nil {
						t.Fatalf("restart %d keep=%v: %v", start, keep, err)
					}
					got, err := os.ReadFile(path)
					if keep && (err != nil || string(got) != string(want)) || !keep && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("restart %d keep=%v bytes=%q: %v", start, keep, got, err)
					}
					if change == "link" {
						if target, err := os.Readlink(filepath.Join(dir, "link")); err != nil || target != "missing" {
							t.Fatalf("link after restart: %q %v", target, err)
						}
					}
				}
			})
		}
	}
}

func TestRecordedConnectionGuardsEveryFolderRelease(t *testing.T) {
	for _, route := range []string{"restart", "merged", "rejected", "cancel", "stopped start", "before final record", "journal only"} {
		t.Run(route, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			root := task.WorkspaceRoot
			roots, err := workspace.LoadBranchRoots(root)
			testutil.FailErr(t, "read branch", err)
			engine := f.boot()
			var release func() error
			switch route {
			case "restart":
				mergeWorker(t, f, task)
				release = func() error {
					removed, err := engine.ReconcileWorkerSandboxes(ctx, []string{f.project})
					if err != nil && removed != 0 {
						t.Fatalf("removed %d before settlement: %v", removed, err)
					}
					return err
				}
			case "merged", "rejected":
				_, err := f.database.ExecContext(ctx, "UPDATE worker_jobs SET status = 'complete', merge_status = ? WHERE id = ?", route, task.ID)
				testutil.FailErr(t, "record disposition", err)
				release = func() error { return engine.Promotions.ReleaseDisposedBranch(ctx, task.ID, engine.Workspace) }
			case "cancel":
				release = func() error { return engine.Queue.Cancel(ctx, task.ID, nil) }
			case "stopped start", "before final record", "journal only":
				if route == "journal only" {
					testutil.FailErr(t, "stop before saving mount identity", engine.Recovery.RemoveMountIdentity(task.ID, task.ID))
				}
				if route != "stopped start" {
					dir := enginepaths.MetaDirForBranchRoot(root)
					meta, err := workspace.LoadJobMeta(dir)
					testutil.FailErr(t, "read mounted roots", err)
					id, err := fspath.EntryIdentity(root)
					testutil.FailErr(t, "read prepared folder", err)
					testutil.FailErr(t, "leave unfinished preparation", workspace.WriteJobMeta(dir, workspace.JobMeta{Roots: meta.Roots, Preparing: id}))
				}
				_, err := f.database.ExecContext(ctx, "UPDATE worker_jobs SET workspace_relpath = NULL, workspace_baseline_id = NULL WHERE id = ?", task.ID)
				testutil.FailErr(t, "leave unbound start", err)
				release = func() error {
					return engine.Workspace.DiscardUnboundBranch(ctx, roots, fixtureRootID, task.ID, func(context.Context) error { return nil })
				}
			}
			f.script.set(adapter.ConnectionServerAlive)
			var unresolved *recovery.UnresolvedSettlementError
			if route == "journal only" {
				if err := release(); err == nil {
					t.Fatal("direct removal trusted an unfinished view without its identity")
				}
				testutil.FailErr(t, "discover serving connection", engine.RecoverWorkerViews(ctx))
			} else {
				_, err := engine.Workspace.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "inventory serving connection", err)
			}
			if err := release(); !errors.As(err, &unresolved) {
				t.Fatalf("unsettled release: %v", err)
			}
			got, found, err := engine.Tasks.ReadTask(ctx, task.ID)
			want := root
			if route == "stopped start" || route == "before final record" || route == "journal only" {
				want = ""
			}
			if err != nil || !found || got.WorkspaceRoot != want {
				t.Fatalf("worker custody: %+v, %v", got, err)
			}
			_, err = os.Stat(root)
			testutil.FailErr(t, "worker folder", err)
			_, err = workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
			testutil.FailErr(t, "worker metadata", err)
			_, err = engine.Recovery.LoadWorkerJournal(task.ID)
			testutil.FailErr(t, "worker journal", err)
			f.script.set(adapter.ConnectionDetached)
			testutil.FailErr(t, "settle detached worker", release())
			if route == "cancel" {
				if got, ok := engine.Tasks.Get(task.ID); !ok || got.Status != api.WorkerStatusCanceled {
					t.Fatalf("after settlement: %+v", got)
				}
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("folder after release: %v", err)
			}
		})
	}
}

func TestReleaseFollowsServingViewWithAnotherActiveRoot(t *testing.T) {
	for _, source := range []string{"adapter", "saved", "unrecorded"} {
		t.Run(source, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			f.bindWorkspace(mountedSelector())
			roots := []projectroot.RootRef{
				{ID: fixtureRootID, Label: "main", Path: f.project, IsPrimary: true},
				{ID: "other", Label: "other", Path: t.TempDir()},
			}
			b, _, err := f.engine.Workspace.CreateWorkerBranch(ctx, roots, "other", "two-roots")
			testutil.FailErr(t, "create worker", err)
			id, ok, err := f.engine.Recovery.LoadMountIdentity(b.ID, b.View.ViewID)
			if err != nil || !ok || !id.Mounted || id.RuntimeViewDir != b.View.RuntimeViewDir {
				t.Fatalf("mounted identity: %+v %v", id, err)
			}
			for _, root := range b.View.Roots {
				rec := adapter.RecordedConnection{
					AdapterID: id.AdapterID, ViewID: id.ViewID, RootID: root.RootID, MountPath: root.WorkspacePath,
					FSName: "worker-" + root.RootID, DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
				}
				if source == "adapter" {
					testutil.FailErr(t, "record adapter connection", adapter.WriteRecordedConnection(id.RuntimeViewDir, rec))
				} else {
					id.Connections = append(id.Connections, rec)
				}
			}
			switch source {
			case "saved":
				testutil.FailErr(t, "preserve serving identity", f.engine.Recovery.RecordMountIdentity(id))
			case "unrecorded":
				testutil.FailErr(t, "remove identity", f.engine.Recovery.RemoveMountIdentity(b.ID, id.ViewID))
			}
			engine := f.boot()
			f.script.set(adapter.ConnectionServerAlive)
			release := func() error {
				return engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: b.ID, Root: b.Root})
			}
			if err := release(); err == nil {
				t.Fatal("removed worker before settlement")
			}
			_, err = os.Stat(b.Root)
			testutil.FailErr(t, "retained folder", err)
			_, err = workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(b.Root))
			testutil.FailErr(t, "retained metadata", err)
			if source == "adapter" {
				_, err := engine.Workspace.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "discover both targets", err)
			}
			if source == "unrecorded" {
				testutil.FailErr(t, "repair identity", engine.Recovery.RecordMountIdentity(id))
			} else if len(f.script.calls()) != len(roots) {
				t.Fatalf("settled views %v", f.script.calls())
			}
			f.script.set(adapter.ConnectionDetached)
			testutil.FailErr(t, "release after detach", release())
			if _, err := os.Stat(b.Root); !os.IsNotExist(err) {
				t.Fatalf("folder after release: %v", err)
			}
		})
	}
}

func TestReleaseBetweenAdapterConnectionAndWorkerJournal(t *testing.T) {
	for _, variant := range []string{"initial", "rebuilt", "initial legacy", "rebuilt legacy"} {
		t.Run(variant, func(t *testing.T) {
			view, legacy := strings.CutSuffix(variant, " legacy")
			ctx := t.Context()
			f := newEngineFixture(t)
			const job = "initial"
			root := enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, job)
			testutil.FailErr(t, "record the folder no worker took", f.engine.Records.ReserveFolder(ctx, job))
			testutil.FailErr(t, "make mounted folder", os.MkdirAll(root, 0o750))
			identity, err := fspath.EntryIdentity(root)
			testutil.FailErr(t, "identify preparation", err)
			if legacy {
				identity = ""
			}
			metaDir := enginepaths.MetaDirForBranchRoot(root)
			testutil.FailErr(t, "record preparation", workspace.WriteJobMeta(metaDir, workspace.JobMeta{
				Roots:     []workspace.JobMetaRoot{{ID: fixtureRootID, Label: "main", Path: f.project, IsPrimary: true}},
				Preparing: identity,
			}))
			runtimeDir := filepath.Join(f.engine.BranchRoot, ".adapter", "another-project-key", view)
			testutil.FailErr(t, "record connection", adapter.WriteRecordedConnection(runtimeDir, adapter.RecordedConnection{
				AdapterID: adapter.AdapterFUSELinux, ViewID: view, RootID: fixtureRootID, MountPath: root,
				FSName: "worker-" + view, DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}))
			release := func() error {
				return f.engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: job, Root: root})
			}
			retained := func() {
				t.Helper()
				if err := release(); err == nil {
					t.Fatal("released without establishing the holder")
				}
				_, err := os.Stat(root)
				testutil.FailErr(t, "preserve worker", err)
				_, err = workspace.LoadJobMeta(metaDir)
				testutil.FailErr(t, "preserve metadata", err)
			}
			f.script.set(adapter.ConnectionServerAlive)
			retained()
			if removed, err := f.engine.ReconcileWorkerSandboxes(ctx, []string{f.project}); removed != 0 || err == nil {
				t.Fatalf("sweep before recovery: removed=%d err=%v", removed, err)
			}
			testutil.FailErr(t, "discover adapter", f.boot().RecoverWorkerViews(ctx))
			retained()
			f.script.set(adapter.ConnectionDetached)
			testutil.FailErr(t, "restart after detach", f.boot().RecoverWorkerViews(ctx))
			if view != job {
				if _, err := f.engine.Recovery.LoadWorkerJournal(view); !os.IsNotExist(err) {
					t.Fatalf("assigned an unowned connection by name: %v", err)
				}
			}
			if len(f.script.calls()) < 2 {
				t.Fatalf("missing settlement after detach: %v", f.script.calls())
			}
			testutil.FailErr(t, "release after recovery", release())
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("worker after cleanup: %v", err)
			}
		})
	}
}

func TestReleasedInterruptedCopySettlesOnlyAtStartup(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	root := enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, "old-copy")
	testutil.FailErr(t, "record the folder no worker took", f.engine.Records.ReserveFolder(ctx, "old-copy"))
	dir := enginepaths.MetaDirForBranchRoot(root)
	for _, path := range []string{root, dir} {
		testutil.FailErr(t, "create interrupted copy", os.MkdirAll(path, 0o750))
	}
	// Captured from the released writer after branch creation, before copying.
	raw, err := os.ReadFile("testdata/interrupted-1.0.2.json")
	testutil.FailErr(t, "read released worker record", err)
	testutil.FailErr(t, "restore interrupted copy", os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o600))
	sweep := func() (int, error) {
		return f.engine.ReconcileWorkerSandboxes(ctx, []string{f.project})
	}
	if n, err := sweep(); n != 0 || err == nil {
		t.Fatalf("unsettled copy removed=%d err=%v", n, err)
	}
	for range 2 {
		testutil.FailErr(t, "settle copy at startup", f.boot().RecoverWorkerViews(ctx))
		meta, err := workspace.LoadJobMeta(dir)
		if present, readErr := workspace.BranchTreePresent(root); readErr != nil || err != nil || !meta.Settled || meta.SnapshotComplete || meta.PreparationKind != "" || present {
			t.Fatalf("unfinished copy after settlement: %+v err=%v", meta, err)
		}
	}
	if n, err := sweep(); n != 1 || err != nil {
		t.Fatalf("settled copy removed=%d err=%v", n, err)
	}
}
