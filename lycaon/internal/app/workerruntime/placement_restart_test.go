//go:build darwin || linux

package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func restartFixture(t *testing.T, project string) *engineFixture {
	t.Helper()
	f := newEngineFixtureAt(t, testdbfixture.Open(t, "restart.db"), project)
	f.filesystem.CloneFile = testvolume.CopyAsClone
	f.bindWorkspace(nil)
	t.Cleanup(func() {
		_, err := workerplacement.Purge(context.WithoutCancel(t.Context()), f.stateRoot)
		testutil.FailErr(t, "release placement", err)
		fseffect.ReleaseCachedParents(filepath.Dir(project))
	})
	return f
}

func TestOfflineWorkerStartup(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	otherDisk, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for _, changed := range []bool{false, true} {
		name := "same"
		if changed {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			checkOfflineWorker(t, volume, otherDisk, name, changed)
		})
	}
}

func checkOfflineWorker(t *testing.T, volume, otherDisk *testvolume.Volume, name string, changed bool) {
	f := restartFixture(t, volume.Dir(t, name))
	task := f.claimDefaultWorker()
	if enginepaths.WorkerPlacementFolderOf(task.WorkspaceRoot) == "" {
		t.Fatal("worker was not placed on the second volume")
	}
	journal := recovery.WorkerLifecycleJournal{
		WorkerID: task.ID, ViewID: "rebuilt-view", TaskID: task.ID, ProjectID: task.ProjectID,
		AdapterID: adapter.AdapterFUSELinux, BootID: "test-boot",
	}
	testutil.FailErr(t, "record rebuilt view", f.engine.Recovery.SaveWorkerJournal(journal))
	journal, err := f.engine.Recovery.LoadWorkerJournal(task.ID)
	testutil.FailErr(t, "read rebuilt journal", err)
	dir := filepath.Join(f.engine.BranchRoot, ".adapter", filepath.Base(filepath.Dir(task.WorkspaceRoot)), journal.ViewID)
	testutil.FailErr(t, "record rebuilt connection", adapter.WriteRecordedConnection(dir, adapter.RecordedConnection{
		AdapterID: adapter.AdapterFUSELinux, ViewID: journal.ViewID, RootID: fixtureRootID, MountPath: task.WorkspaceRoot,
		FSName: "rebuilt", DevMajorMinor: "0:998", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
	}))
	before, err := adapter.LoadRecordedConnections(dir)
	testutil.FailErr(t, "connections before startup", err)
	testutil.FailErr(t, "adopt rebuilt view", f.engine.Recovery.AdoptRecordedView(recovery.RecordedView{
		WorkerID: task.ID, ViewID: journal.ViewID, TaskID: task.ID, ProjectID: task.ProjectID,
		AdapterID: adapter.AdapterFUSELinux, Mounted: true, Connections: before, RuntimeViewDir: dir,
	}))
	identities, err := f.engine.Recovery.ListMountIdentities(task.ID)
	testutil.FailErr(t, "identities before startup", err)
	metadata, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot))
	testutil.FailErr(t, "metadata before startup", err)
	peer := f.claimJob()
	local := enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, peer.ID)
	testutil.FailErr(t, "create peer", os.MkdirAll(local, 0o700))
	testutil.FailErr(t, "record peer", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(local), workspace.JobMeta{
		Roots: metadata.Roots, SnapshotComplete: true,
	}))
	workertest.BindBranch(t, f.database, peer.ID, local)
	second := f.claimJob()
	project := otherDisk.Dir(t, name)
	testutil.FailErr(t, "seed peer", os.WriteFile(filepath.Join(project, "other.txt"), []byte("other"), 0o644))
	otherBranch, err := f.engine.Workspace.CreateWorkerWorkspace(t.Context(), project, second.ID)
	testutil.FailErr(t, "prepare second peer", err)
	if enginepaths.WorkerPlacementFolderOf(otherBranch.Root) == "" {
		t.Fatal("second peer was not placed on its own disk")
	}
	workertest.BindBranch(t, f.database, second.ID, otherBranch.Root)
	t.Cleanup(func() { fseffect.ReleaseCachedParents(otherDisk.Root) })
	fseffect.ReleaseCachedParents(volume.Root)
	volume.Eject(t)
	next := f.boot()
	testutil.FailErr(t, "offline startup", next.RecoverWorkerViews(t.Context()))
	volume.Remount(t)
	row, err := db.New(f.database).GetWorkerJob(t.Context(), task.ID)
	testutil.FailErr(t, "worker after restart", err)
	for _, active := range []*api.WorkerTask{peer, second} {
		other, err := db.New(f.database).GetWorkerJob(t.Context(), active.ID)
		testutil.FailErr(t, "peer after restart", err)
		if other.CancelRequestedAt.Valid || other.Status != string(active.Status) {
			t.Errorf("peer status=%s cancellation=%v", other.Status, other.CancelRequestedAt.Valid)
		}
		_, lease, _, err := next.Queue.Branches.EnsureWorkerBranch(t.Context(), active.ID)
		testutil.FailErr(t, "lease peer", err)
		lease.Release()
	}
	if row.CancelRequestedAt.Valid || row.Status != string(task.Status) || len(f.script.calls()) != 0 {
		t.Errorf("offline worker status=%s cancellation=%v settlements=%v", row.Status, row.CancelRequestedAt.Valid, f.script.calls())
	}
	mounts, err := next.Recovery.ListMountIdentities(task.ID)
	if err != nil || len(mounts) == 0 || !reflect.DeepEqual(identities, mounts) {
		t.Fatalf("offline view identities changed: %+v err=%v", mounts, err)
	}
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot))
	if err != nil || !meta.SnapshotComplete || !reflect.DeepEqual(metadata, meta) {
		t.Fatalf("offline branch marked for rebuild: %+v err=%v", meta, err)
	}
	after, err := adapter.LoadRecordedConnections(dir)
	testutil.FailErr(t, "connections after startup", err)
	got, err := next.Recovery.LoadWorkerJournal(task.ID)
	if err != nil || !reflect.DeepEqual(got, journal) || !reflect.DeepEqual(before, after) {
		t.Fatalf("offline custody changed: journal=%+v err=%v connections=%+v", got, err, after)
	}
	if changed {
		replacement := before[0]
		replacement.Server.Started++
		testutil.FailErr(t, "replace registration", adapter.WriteRecordedConnection(dir, replacement))
		_, lease, _, err := next.Queue.Branches.EnsureWorkerBranch(t.Context(), task.ID)
		if lease != nil || !errors.Is(err, workspace.ErrBranchRetained) || len(f.script.calls()) != 0 {
			t.Fatalf("changed registration: lease=%v err=%v settled=%v", lease, err, f.script.calls())
		}
		return
	}
	checkIndependentSettlement(t, f, task.ID, task.WorkspaceRoot, peer.ID)
	if !reflect.DeepEqual(f.script.calls(), []string{journal.ViewID}) {
		t.Errorf("connections settled %v", f.script.calls())
	}
}

func TestChangedPreparationReportsTheRetainedFolder(t *testing.T) {
	ctx := t.Context()
	f := restartFixture(t, t.TempDir())
	testdbseed.InsertSession(t, f.database, "parent", testdbseed.DefaultProjectID)
	id, err := f.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, AgentType: "implementer", Prompt: "Edit", Brief: "Edit",
	})
	testutil.FailErr(t, "enqueue", err)
	root := seedPreparation(t, f, id, "changed", false)
	next := f.boot()
	task, err := next.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job", err)
	if task == nil || task.ID != id {
		t.Fatalf("expected job %s, got %+v", id, task)
	}
	_, claimErr := next.Queue.Branches.ClaimWorkerBranch(ctx, id)
	if !errors.Is(claimErr, workspace.ErrBranchRetained) {
		t.Fatalf("changed folder accepted: %v", claimErr)
	}
	var notified string
	next.Queue.SetRoundDeliveryHooks(nil, func(_ context.Context, parent string) { notified = parent })
	won, err := next.Queue.Fail(ctx, task, claimErr)
	testutil.FailErr(t, "settle refused claim", err)
	pending, err := next.Tasks.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "read coordinator outcomes", err)
	if !won || notified != "parent" || len(pending) != 1 || pending[0].ID != id || pending[0].ParentSessionID != notified ||
		pending[0].Status != api.WorkerStatusFailed || !strings.Contains(pending[0].Error, root) {
		t.Fatalf("won=%v notified=%q outcomes=%+v", won, notified, pending)
	}
	assertBranchBytes(t, root, "interrupted")
}

func TestWorkerPreparationRestart(t *testing.T) {
	restartAtEachWrite(t, nil)
}

func TestPlacedWorkerPreparationRestart(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	restartAtEachWrite(t, volume)
}

func TestClearedFolderReturnsAfterOfflineStartup(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	f := restartFixture(t, volume.Dir(t, "cleared"))
	b, err := f.engine.Workspace.CreateWorkerWorkspace(ctx, f.project, "cleared")
	testutil.FailErr(t, "prepare", err)
	if enginepaths.WorkerPlacementFolderOf(b.Root) == "" {
		t.Fatal("worker not on removable volume")
	}
	testutil.FailErr(t, "evict", workspace.EvictJobTree(ctx, f.stateRoot, b.Root, nil))
	before, err := workspace.ReadBranchMeta(f.stateRoot, b.Root)
	testutil.FailErr(t, "read eviction", err)
	if before.Release == nil || !before.Release.Evicted {
		t.Fatal("missing eviction proof")
	}
	fseffect.ReleaseCachedParents(volume.Root)
	volume.Eject(t)
	next := f.boot()
	testutil.FailErr(t, "offline startup", next.RecoverWorkerViews(ctx))
	volume.Remount(t)
	testutil.FailErr(t, "return evicted worker", next.Workspace.CheckFolder(ctx, b.Root))
	after, err := workspace.ReadBranchMeta(f.stateRoot, b.Root)
	testutil.FailErr(t, "read returned eviction", err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("changed eviction proof: before=%+v after=%+v", before.Release, after.Release)
	}
	if _, err := os.Lstat(b.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("evicted folder appeared: %v", err)
	}
}

func TestWorkerPreparationReturnsAfterOfflineStartup(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for _, step := range []string{"reservation", "mirror-dir", "mirror", "tree", "meta-dir", "layout", "snapshot", "complete", "changed"} {
		t.Run(step, func(t *testing.T) {
			f := restartFixture(t, volume.Dir(t, step))
			id, claim := restartClaim(t, f, "job")
			root := seedPreparation(t, f, id, step, true)
			fseffect.ReleaseCachedParents(volume.Root)
			volume.Eject(t)
			next := f.boot()
			testutil.FailErr(t, "offline discovery", next.RecoverWorkerViews(t.Context()))
			volume.Remount(t)
			recovered, err := claim(false)
			if step == "changed" {
				if !errors.Is(err, workspace.ErrBranchRetained) {
					t.Fatalf("changed copy: %v", err)
				}
				assertBranchBytes(t, root, "interrupted")
				return
			}
			testutil.FailErr(t, "claim returned preparation", err)
			if recovered != root {
				t.Fatalf("got %s, want %s", recovered, root)
			}
			if step == "complete" {
				assertBranchBytes(t, root, "edited")
			} else {
				assertBranchBytes(t, root, "trunk\n")
			}
		})
	}
}

func restartAtEachWrite(t *testing.T, volume *testvolume.Volume) {
	steps := []string{"reservation", "tree", "meta-dir", "layout", "snapshot", "complete", "changed", "checkpoint"}
	if volume != nil {
		steps = append(steps, "mirror-dir", "mirror")
	}
	for _, holder := range []string{"lane", "job"} {
		if holder == "job" {
			steps = append(steps, "replaced")
		}
		for _, step := range steps {
			t.Run(holder+"/"+step, func(t *testing.T) {
				project := t.TempDir()
				if volume != nil {
					project = volume.Dir(t, holder+"-"+step)
				}
				f := restartFixture(t, project)
				id, claim := restartClaim(t, f, holder)
				root := seedPreparation(t, f, id, step, volume != nil)
				if step == "replaced" {
					testutil.FailErr(t, "move preparation", os.Rename(root, root+".original"))
					testutil.FailErr(t, "replace tree", os.Mkdir(root, 0o700))
					testutil.FailErr(t, "edit replacement", os.WriteFile(filepath.Join(root, "app.txt"), []byte("replacement"), 0o600))
				}
				f.boot()
				recovered, err := claim(false)
				if holder == "job" && (step == "checkpoint" || step == "changed" || step == "replaced") {
					if !errors.Is(err, workspace.ErrBranchRetained) {
						t.Fatalf("%s accepted: %v", step, err)
					}
					if step == "replaced" {
						assertBranchBytes(t, root, "replacement")
						assertBranchBytes(t, root+".original", "interrupted")
					} else {
						assertBranchBytes(t, root, "interrupted")
					}
					return
				}
				testutil.FailErr(t, "reclaim without sweep", err)
				if holder == "lane" {
					if recovered == root || (enginepaths.WorkerPlacementFolderOf(recovered) != "") != (volume != nil) {
						t.Fatalf("expected a fresh lane on the project disk, got %s after %s", recovered, root)
					}
					if step == "snapshot" || step == "changed" || step == "checkpoint" {
						assertBranchBytes(t, root, "interrupted")
					}
					if step == "checkpoint" {
						meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
						testutil.FailErr(t, "read retained checkpoint", err)
						if meta.LastPublishedCheckpointID != "retained" {
							t.Fatalf("lost checkpoint: %+v", meta)
						}
					}
					root = recovered
				} else if recovered != root {
					t.Fatalf("recovered %s, want %s", recovered, root)
				}
				if step == "complete" {
					assertBranchBytes(t, root, "edited")
					assertBranchFile(t, root, "added", "new")
					if _, err := os.Lstat(filepath.Join(root, "deleted")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("deleted file came back: %v", err)
					}
				} else {
					assertBranchBytes(t, root, "trunk\n")
				}
				testutil.FailErr(t, "edit after binding", os.WriteFile(filepath.Join(root, "app.txt"), []byte("bound"), 0o600))
				f.boot()
				again, err := claim(true)
				testutil.FailErr(t, "claim bound branch", err)
				if again != root {
					t.Fatalf("bound branch changed from %s to %s", root, again)
				}
				assertBranchBytes(t, root, "bound")
			})
		}
	}
}

func assertBranchBytes(t *testing.T, root, want string) {
	t.Helper()
	assertBranchFile(t, root, "app.txt", want)
}

func assertBranchFile(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != want {
		t.Fatalf("branch file %q, want %q: %v", got, want, err)
	}
}

func restartClaim(t *testing.T, f *engineFixture, owner string) (string, func(bool) (string, error)) {
	if owner == "job" {
		task := f.claimJob()
		return task.ID, func(bool) (string, error) {
			got, err := f.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), task.ID)
			if err != nil {
				return "", err
			}
			if got.WorkspaceStateRoot != f.stateRoot {
				t.Fatalf("claimed %s under %s, want %s", got.WorkspaceRoot, got.WorkspaceStateRoot, f.stateRoot)
			}
			return got.WorkspaceRoot, nil
		}
	}
	testdbseed.InsertSession(t, f.database, "parent", testdbseed.DefaultProjectID)
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
	w, err := f.engine.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "worker", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	return uuid.NewString(), func(bound bool) (string, error) {
		s := workerlane.New(f.engine.Workspace, f.engine.Records)
		b, err := s.Admit(t.Context(), workerlane.Request{
			Actor: actor, Op: workerrecords.Op{ID: "prepare"}, WorkerID: w.WorkerID,
			Roots:        []projectroot.RootRef{{ID: fixtureRootID, Label: filepath.Base(f.project), Path: f.project, IsPrimary: true}},
			ActiveRootID: fixtureRootID, Facts: workerlane.Facts{Write: true, HasLane: bound},
		})
		return b.Root, err
	}
}

func seedPreparation(t *testing.T, f *engineFixture, id, step string, placed bool) string {
	t.Helper()
	if step == "complete" {
		deleted := filepath.Join(f.project, "deleted")
		testutil.FailErr(t, "seed file to delete", os.WriteFile(deleted, []byte("old"), 0o600))
		roots := []projectroot.RootRef{{ID: fixtureRootID, Label: filepath.Base(f.project), Path: f.project, IsPrimary: true}}
		binding, _, err := f.engine.Workspace.CreateWorkerBranch(t.Context(), roots, fixtureRootID, id)
		testutil.FailErr(t, "finish copy before publishing the binding", err)
		if (enginepaths.WorkerPlacementFolderOf(binding.Root) != "") != placed {
			t.Fatalf("wrong disk for %s", binding.Root)
		}
		assertBranchBytes(t, binding.Root, "trunk\n")
		assertBranchFile(t, binding.Root, "deleted", "old")
		testutil.FailErr(t, "edit project", os.WriteFile(filepath.Join(f.project, "app.txt"), []byte("edited"), 0o644))
		testutil.FailErr(t, "remove project file", os.Remove(deleted))
		testutil.FailErr(t, "add project file", os.WriteFile(filepath.Join(f.project, "added"), []byte("new"), 0o600))
		return binding.Root
	}
	d, err := workerplacement.Decide(t.Context(), workerplacement.Request{
		StateRoot: f.stateRoot, StateBranches: f.engine.BranchRoot, ProjectKey: enginepaths.ProjectKey(f.project), JobID: id,
		AttachedRoots: []string{f.project}, SourceRoots: []string{f.project},
		Probe: func(context.Context, string) (bool, error) { return true, nil },
	})
	testutil.FailErr(t, "reserve", err)
	if (d.Folder != nil) != placed {
		t.Fatalf("wrong placement: %+v", d)
	}
	root := enginepaths.JobBranchDir(d.Base, f.project, id)
	if step == "reservation" {
		return root
	}
	meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: fixtureRootID, Path: f.project, IsPrimary: true, Label: filepath.Base(f.project)}}}
	if placed {
		mirror := enginepaths.MetaDirForBranchRoot(enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, id))
		testutil.FailErr(t, "create mirror", os.MkdirAll(mirror, 0o700))
		if step == "mirror-dir" {
			return root
		}
		testutil.FailErr(t, "record mirror", workspace.WriteJobMeta(mirror, meta))
		if step == "mirror" {
			return root
		}
	}
	testutil.FailErr(t, "make tree", os.MkdirAll(root, 0o700))
	if step == "tree" {
		return root
	}
	dir := enginepaths.MetaDirForBranchRoot(root)
	testutil.FailErr(t, "make metadata", os.MkdirAll(dir, 0o700))
	if step == "meta-dir" {
		return root
	}
	meta.Preparing, err = fspath.EntryIdentity(root)
	testutil.FailErr(t, "identify preparation", err)
	testutil.FailErr(t, "write layout", workspace.WriteJobMeta(dir, meta))
	if step == "layout" {
		return root
	}
	testutil.FailErr(t, "partial snapshot", os.WriteFile(filepath.Join(root, "app.txt"), []byte("interrupted"), 0o600))
	if step == "changed" || step == "checkpoint" {
		meta.Preparing = ""
		meta.SnapshotComplete = step == "changed"
		if step == "checkpoint" {
			meta.LastPublishedCheckpointID = "retained"
		}
		testutil.FailErr(t, "write snapshot metadata", workspace.WriteJobMeta(dir, meta))
	}
	return root
}

func TestReturningWorkerVolume(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	f := restartFixture(t, volume.Dir(t, "project"))
	task := f.claimDefaultWorker()
	if enginepaths.WorkerPlacementFolderOf(task.WorkspaceRoot) == "" {
		t.Fatal("expected a worker on a second volume")
	}
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "app.txt"), []byte("kept"), 0o600))
	before, err := workerplacement.Load(f.stateRoot)
	testutil.FailErr(t, "registration", err)
	fseffect.ReleaseCachedParents(volume.Root)
	volume.Eject(t)
	next := f.boot()
	testutil.FailErr(t, "offline startup", next.RecoverWorkerViews(t.Context()))
	volume.Remount(t)
	row, err := db.New(f.database).GetWorkerJob(t.Context(), task.ID)
	testutil.FailErr(t, "worker", err)
	after, err := workerplacement.Load(f.stateRoot)
	testutil.FailErr(t, "after startup", err)
	if row.CancelRequestedAt.Valid || row.Status != string(task.Status) || !reflect.DeepEqual(before, after) {
		t.Fatalf("status=%s cancel=%v registry=%+v want %+v", row.Status, row.CancelRequestedAt.Valid, after, before)
	}
	assertBranchBytes(t, task.WorkspaceRoot, "kept")
	claimed, err := next.Queue.Branches.ClaimWorkerBranch(t.Context(), task.ID)
	testutil.FailErr(t, "resume with the disk back", err)
	assertBranchBytes(t, claimed.WorkspaceRoot, "kept")
}

func TestDestroyMissingProject(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for _, project := range []string{t.TempDir(), volume.Dir(t, "project")} {
		f := restartFixture(t, project)
		root := seedPreparation(t, f, "job", "reservation", filepath.Dir(project) == volume.Root)
		err := f.engine.Workspace.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: "job", Root: root})
		testutil.FailErr(t, "remove absent worker", err)
		r, err := workerplacement.Load(f.stateRoot)
		testutil.FailErr(t, "read registry", err)
		if len(r.Branches) != 0 {
			t.Fatalf("missing project retained registration: %+v", r)
		}
	}
}

func TestWorkerWaitsForItsOwnVolume(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	f := restartFixture(t, volume.Dir(t, "project"))
	ctx := t.Context()
	first := seedPreparation(t, f, "released", "reservation", true)
	path := enginepaths.WorkerPlacementFolderOf(first)
	swap := func(from, to string) {
		t.Helper()
		fseffect.ReleaseCachedParents(volume.Root)
		testutil.FailErr(t, "exchange volumes", os.Rename(from, to))
	}
	swap(path, path+".first")
	if err := workerplacement.ForgetBranch(ctx, f.stateRoot, enginepaths.ProjectKey(f.project), "released"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release on absent volume: %v", err)
	}
	task := f.claimDefaultWorker()
	if enginepaths.WorkerPlacementFolderOf(task.WorkspaceRoot) != path {
		t.Fatal("second worker did not use the same mount point")
	}
	testutil.FailErr(t, "write second worker", os.WriteFile(filepath.Join(task.WorkspaceRoot, "app.txt"), []byte("kept"), 0o600))
	before, err := workerplacement.Load(f.stateRoot)
	testutil.FailErr(t, "registered worker", err)
	swap(path, path+".second")
	swap(path+".first", path)
	next := f.boot()
	testutil.FailErr(t, "startup on earlier volume", next.RecoverWorkerViews(ctx))
	if _, lease, _, err := next.Queue.Branches.EnsureWorkerBranch(ctx, task.ID); lease != nil || !errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		if lease != nil {
			lease.Release()
		}
		t.Fatalf("worker on wrong disk: %v", err)
	}
	row, err := db.New(f.database).GetWorkerJob(ctx, task.ID)
	testutil.FailErr(t, "worker on earlier volume", err)
	after, err := workerplacement.Load(f.stateRoot)
	testutil.FailErr(t, "read registration", err)
	if row.CancelRequestedAt.Valid || row.Status != string(task.Status) || !reflect.DeepEqual(before, after) || len(f.script.calls()) != 0 {
		t.Fatalf("worker changed: status=%s cancel=%v registry=%+v settlements=%v", row.Status, row.CancelRequestedAt.Valid, after, f.script.calls())
	}
	swap(path, path+".first")
	swap(path+".second", path)
	assertBranchBytes(t, task.WorkspaceRoot, "kept")
	_, lease, _, err := next.Queue.Branches.EnsureWorkerBranch(ctx, task.ID)
	testutil.FailErr(t, "resume second worker", err)
	defer lease.Release()
	assertBranchBytes(t, lease.Root, "kept")
}
