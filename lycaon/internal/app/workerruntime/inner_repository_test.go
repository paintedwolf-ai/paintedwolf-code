package workerruntime

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// projectWithInnerRepository makes the fixture's project a repository that names a commit of library's.
func projectWithInnerRepository(f *engineFixture) (library string) {
	f.t.Helper()
	library = filepath.Join(f.project, "library")
	writeTreeFile(f.t, f.project, "library/code.txt", "library\n")
	gittest.InitCommit(f.t, library, "library source")
	gittest.InitCommit(f.t, f.project, "source")
	return library
}

// commitAs commits everything in a worker's repository.
func commitAs(t *testing.T, dir string) string {
	t.Helper()
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, emptyCommit...)
	return strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
}

// land brings a stopped worker's checkpoint into the project. With fault, the last step fails and the
// whole landing is taken back.
func (f *engineFixture) land(task *api.WorkerTask, fault bool) *checkpoint.PromotionJournalRecord {
	f.t.Helper()
	_, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	if err != nil || id == "" {
		f.t.Fatalf("checkpoint %q, %v", id, err)
	}
	targets := map[string]string{fixtureRootID: f.project}
	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: checkpointStore(f), TargetRoots: targets, PrimaryRoot: fixtureRootID,
		RetainedGitObjects: workspace.BranchGitObjectStores(f.stateRoot, task.WorkspaceRoot),
	})
	testutil.FailErr(f.t, "promoter", err)
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(f.t.TempDir(), "tx"), ID: id})
	testutil.FailErr(f.t, "begin", err)
	record, err := f.engine.Recovery.PromoteStackedCheckpoint(f.t.Context(), recovery.StackedPromotionRequest{
		ChildCheckpointID: id, TargetRoots: targets, Promoter: promoter, Transaction: txn, ImportGitRefs: true,
	})
	testutil.FailErr(f.t, "land", err)
	if fault {
		testutil.FailErr(f.t, "take the landing back", txn.Rollback(f.t.Context()))
		return record
	}
	testutil.FailErr(f.t, "finish the landing", txn.Commit())
	return record
}

func workerRefs(t *testing.T, repository string) string {
	t.Helper()
	return gittest.Run(t, repository, "for-each-ref", "--format=%(objectname)", "refs/lycaon/workers")
}

// The commits of every repository the worker used reach the project together, or none does. So the
// project never names an inner commit that the worker made and it did not get.
func TestCommitsOfAnInnerRepositoryLandWithTheOuterOnes(t *testing.T) {
	for _, fault := range []bool{true, false} {
		t.Run(map[bool]string{true: "taken back", false: "landed"}[fault], func(t *testing.T) {
			f := newEngineFixture(t)
			library := projectWithInnerRepository(f)
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "library/code.txt", "changed\n")
			inner := commitAs(t, filepath.Join(task.WorkspaceRoot, "library"))
			outer := commitAs(t, task.WorkspaceRoot)
			testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

			f.land(task, fault)
			for repository, oid := range map[string]string{library: inner, f.project: outer} {
				if got := workerRefs(t, repository); strings.Contains(got, oid) == fault {
					t.Errorf("refs of %s: %q, commit %s", repository, got, oid)
				}
			}
			if !fault {
				if named := gittest.Run(t, f.project, "rev-parse", outer+":library"); strings.TrimSpace(named) != inner {
					t.Fatalf("the outer commit names %q, want %s", named, inner)
				}
				gittest.Run(t, library, "cat-file", "-e", inner+"^{tree}")
			}
		})
	}
}

// A mounted worker keeps its repositories beside its records. A checkpoint holds the one further down too.
func TestACheckpointHoldsTheCommitsOfAnInnerRepository(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	task := f.claimMountedWorker()
	repository := f.mountedRepository(task, "library")
	gittest.Run(t, f.project, append([]string{"--git-dir", repository}, emptyCommit...)...)
	oid := strings.TrimSpace(gittest.Run(t, f.project, "--git-dir", repository, "rev-parse", "HEAD"))
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	_, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	testutil.FailErr(t, "read the checkpoint's name", err)
	manifest, err := f.engine.Recovery.VerifyCheckpointReconstructible(t.Context(), id)
	testutil.FailErr(t, "verify the checkpoint", err)
	saved := manifest.PrivateGit.Roots[checkpoint.RepositoryKey(fixtureRootID, "library")]
	if saved.Refs[saved.HeadRef] != oid {
		t.Fatalf("checkpoint holds %+v, want %s", manifest.PrivateGit, oid)
	}
	if records, err := f.engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 0 {
		t.Fatalf("saved commits were also moved to the recovery folder: %+v, %v", records, err)
	}
}

// What the project did meanwhile is no reason to keep a worker's folder whose work is saved.
func TestAFolderGoesWhenOnlyTheProjectMoved(t *testing.T) {
	f := newEngineFixture(t)
	library := projectWithInnerRepository(f)
	task := f.claimMountedWorker()
	gittest.Run(t, f.project, append([]string{"--git-dir", f.mountedRepository(task, "library")}, emptyCommit...)...)
	testutil.FailErr(t, "hide the repository's folder", os.Remove(filepath.Join(task.WorkspaceRoot, "library")))
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	gittest.Run(t, library, emptyCommit...)
	gittest.Run(t, f.project, emptyCommit...)

	err := f.engine.Workspace.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot})
	if err != nil {
		t.Fatalf("remove the folder: %v", err)
	}
}

// A next round in a new folder finds the commits the earlier one made.
func TestARebuiltFolderHasTheInnerCommits(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	w := f.newLaneWorker()
	f.bindWorkspace(materializedSelector())
	first := w.startRound("job-1", "")
	library := filepath.Join(first.WorkspaceRoot, "library")
	writeTreeFile(t, library, "code.txt", "changed\n")
	inner := commitAs(t, library)
	w.stop("job-1")

	second := w.startRound("job-2", "go on")
	if got := strings.TrimSpace(gittest.Run(t, filepath.Join(second.WorkspaceRoot, "library"), "rev-parse", "HEAD")); got != inner {
		t.Fatalf("second round is at %s, want %s", got, inner)
	}
}

// What a host that ended while it published left behind goes at the next start.
func TestAStartClearsAnUnpublishedCheckpoint(t *testing.T) {
	f := newEngineFixture(t)
	left := checkpoint.CheckpointGitObjectsDir(checkpointStore(f).RootDir(), "cp-unpublished", "")
	writeTreeFile(t, left, "pack/part", "part")
	_, err := f.engine.Recovery.CollectGarbage(t.Context())
	testutil.FailErr(t, "collect", err)
	if _, err := os.Stat(filepath.Dir(left)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the unpublished checkpoint is still there: %v", err)
	}
}

// makeRepository lets a worker create a repository with one commit.
func makeRepository(t *testing.T, dir string) string {
	t.Helper()
	writeTreeFile(t, dir, "made.txt", "made\n")
	gittest.InitCommit(t, dir, "made")
	return strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
}

func (f *engineFixture) checkpointOf(task *api.WorkerTask) checkpoint.Manifest {
	f.t.Helper()
	_, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	testutil.FailErr(f.t, "read the checkpoint's name", err)
	manifest, err := checkpointStore(f).LoadManifest(id)
	testutil.FailErr(f.t, "load the checkpoint", err)
	return manifest
}

// A repository the worker made has no place in the project. Its commits are in the checkpoint, its files
// land, and its commits go to the recovery folder, where a clone gets at them.
func TestARepositoryTheWorkerMadeIsKept(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	task := f.claimMaterializedWorker()
	oid := makeRepository(t, filepath.Join(task.WorkspaceRoot, "tool"))
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	manifest := f.checkpointOf(task)
	saved := manifest.PrivateGit.Roots[checkpoint.RepositoryKey(fixtureRootID, "tool")]
	if !saved.Made || saved.Refs[saved.HeadRef] != oid {
		t.Fatalf("checkpoint holds %+v, want %s", manifest.PrivateGit, oid)
	}
	roots := map[string]string{fixtureRootID: f.project}
	kept, remove, err := f.engine.Recovery.KeepRepositories(t.Context(), manifest, task.ID, roots)
	testutil.FailErr(t, "keep", err)
	if len(kept) != 1 || kept[0].Path.Rel != "tool" {
		t.Fatalf("kept %+v", kept)
	}
	f.land(task, false)
	clone := filepath.Join(t.TempDir(), "clone")
	gittest.Run(t, f.project, "clone", "-q", kept[0].Folder, clone)
	if got := strings.TrimSpace(gittest.Run(t, clone, "rev-parse", "HEAD")); got != oid {
		t.Fatalf("the clone is at %s, want %s", got, oid)
	}
	if _, err := os.Stat(filepath.Join(f.project, "tool", "made.txt")); err != nil {
		t.Fatalf("the files did not land: %v", err)
	}
	testutil.FailErr(t, "take back", remove())
	if _, err := os.Stat(kept[0].Folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a landing that was taken back left %v", err)
	}
}

// copyIn writes the folder tool into a mounted view.
func copyIn(t *testing.T, core *layeredfs.Core, tool string) {
	t.Helper()
	testutil.FailErr(t, "copy the repository in", fs.WalkDir(os.DirFS(tool), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: path.Join("tool", rel)}
		if entry.IsDir() {
			_, err = core.Mkdir(to, 0o755)
			return err
		}
		data, err := os.ReadFile(filepath.Join(tool, rel))
		if err == nil {
			_, err = core.WriteFile(to, data, 0o644)
		}
		return err
	}))
}

// In a mounted folder the .git of a repository the worker makes is among its changes.
func TestACheckpointHoldsTheRepositoryAMountedWorkerMade(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	task := f.claimMountedWorker()
	tool := filepath.Join(t.TempDir(), "tool")
	oid := makeRepository(t, tool)
	core := f.liveView(task.WorkspaceRoot).Core
	copyIn(t, core, tool)
	behind := layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "behind"}
	_, err := core.Mkdir(behind, 0o755)
	testutil.FailErr(t, "make a folder", err)
	_, err = core.Symlink("../tool/.git", layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "behind/.git"})
	testutil.FailErr(t, "link a repository", err)
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	git := f.checkpointOf(task).PrivateGit
	saved := git.Roots[checkpoint.RepositoryKey(fixtureRootID, "tool")]
	if !saved.Made || saved.Refs[saved.HeadRef] != oid {
		t.Errorf("checkpoint holds %+v, want %s", saved, oid)
	}
	if want := (checkpoint.UnsavedRepository{Path: behind, Reason: "not_followed"}); len(git.Unsaved) != 1 || git.Unsaved[0] != want {
		t.Errorf("unsaved repositories %+v, want %+v", git.Unsaved, want)
	}
}

// A clone can have any size and the worker's writes wait during the hold, so the checkpoint uses the files
// and objects it copied before. Here the view's own ones are unusable from the start of the hold.
func TestTheHoldOfACheckpointReadsNothingOfACloneCopiedBefore(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	task := f.claimMountedWorker()
	tool := filepath.Join(t.TempDir(), "tool")
	oid := makeRepository(t, tool)
	view := f.liveView(task.WorkspaceRoot)
	copyIn(t, view.Core, tool)
	copied := map[string]bool{"made\n": true}
	testutil.FailErr(t, "list objects", filepath.WalkDir(filepath.Join(tool, ".git", "objects"), func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(name)
		copied[string(data)] = true
		return err
	}))
	damaged := 0
	f.bound.LinuxAdapter.(*adaptertest.Mounted).Held = func(string) {
		testutil.FailErr(t, "damage the view's files", filepath.WalkDir(view.BackingDir, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(name)
			if err != nil || !copied[string(data)] {
				return err
			}
			damaged++
			return os.Truncate(name, 0)
		}))
	}
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	saved := f.checkpointOf(task)
	git := saved.PrivateGit
	if damaged < len(copied) {
		t.Fatalf("damaged %d of %d files", damaged, len(copied))
	}
	repo := git.Roots[checkpoint.RepositoryKey(fixtureRootID, "tool")]
	if !repo.Made || repo.Refs[repo.HeadRef] != oid {
		t.Errorf("checkpoint holds %+v, unsaved %+v, want %s", repo, git.Unsaved, oid)
	}
	made, err := checkpointStore(f).ReadEntryContent(saved.CheckpointID, layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "tool/made.txt"})
	testutil.FailErr(t, "read the checked-out file", err)
	if string(made) != "made\n" {
		t.Errorf("the checked-out file holds %q", made)
	}
}

func TestARebuiltFolderHasTheRepositoryTheWorkerMade(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	w := f.newLaneWorker()
	f.bindWorkspace(materializedSelector())
	first := w.startRound("job-1", "")
	oid := makeRepository(t, filepath.Join(first.WorkspaceRoot, "tool"))
	w.stop("job-1")
	second := w.startRound("job-2", "go on")
	tool := filepath.Join(second.WorkspaceRoot, "tool")
	if got := strings.TrimSpace(gittest.Run(t, tool, "rev-parse", "HEAD")); got != oid {
		t.Fatalf("second round is at %s, want %s", got, oid)
	}
	if changed := gittest.Run(t, tool, "status", "--porcelain"); changed != "" {
		t.Fatalf("the rebuilt repository differs from its commit: %s", changed)
	}
}

// What a checkpoint cannot or should not hold is named, and stops no checkpoint.
func TestRepositoriesACheckpointLeavesOutAreNamed(t *testing.T) {
	f := newEngineFixture(t)
	outside := filepath.Join(t.TempDir(), "outside")
	makeRepository(t, outside)
	writeTreeFile(t, filepath.Join(f.project, "vendor", "used"), "code.txt", "used\n")
	gittest.InitCommit(t, filepath.Join(f.project, "vendor", "used"), "used source")
	gittest.InitCommit(t, f.project, "source")
	task := f.claimMaterializedWorker()
	root := task.WorkspaceRoot
	writeTreeFile(t, root, "vendor/used/code.txt", "changed\n")
	vendored := commitAs(t, filepath.Join(root, "vendor", "used"))
	makeRepository(t, filepath.Join(root, "node_modules", "one"))
	makeRepository(t, filepath.Join(root, "node_modules", "two"))
	writeTreeFile(t, root, "linked/.git", "gitdir: "+filepath.Join(outside, ".git")+"\n")
	testutil.FailErr(t, "make a folder", os.Mkdir(filepath.Join(root, "behind"), 0o755))
	testutil.FailErr(t, "link a repository", os.Symlink(filepath.Join(outside, ".git"), filepath.Join(root, "behind", ".git")))
	writeTreeFile(t, root, "broken/.git/HEAD", strings.Repeat("a", 40)+"\n")
	gittest.Run(t, root, "clone", "-q", outside, "plain-clone")
	makeRepository(t, filepath.Join(root, "headless"))
	testutil.FailErr(t, "remove HEAD", os.Remove(filepath.Join(root, "headless", ".git", "HEAD")))
	// Neither of these has a commit to lose.
	writeTreeFile(t, root, "uncommitted/code.txt", "new\n")
	gittest.Init(t, filepath.Join(root, "uncommitted"))
	writeTreeFile(t, root, "hollow/.git/description", "no repository\n")
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	git := f.checkpointOf(task).PrivateGit
	named := map[string]string{}
	for _, unsaved := range git.Unsaved {
		named[unsaved.Path.Rel] = unsaved.Reason
	}
	want := map[string]string{"node_modules": "cached", "linked": "outside", "behind": "not_followed", "broken": "unreadable", "headless": "unreadable"}
	if !maps.Equal(named, want) {
		t.Errorf("unsaved repositories %v, want %v", named, want)
	}
	key := checkpoint.RepositoryKey(fixtureRootID, "vendor/used")
	if saved := git.Roots[key]; saved.Made || saved.Refs[saved.HeadRef] != vendored {
		t.Errorf("the project's repository below vendor: %+v, want %s", saved, vendored)
	}
	for other := range git.Roots {
		if other != key {
			t.Errorf("checkpoint holds the repository %s", other)
		}
	}
}

// A commit that nobody has here stops no landing. The landing names it.
func TestALandingNamesAnInnerCommitNobodyHas(t *testing.T) {
	f := newEngineFixture(t)
	projectWithInnerRepository(f)
	task := f.claimMaterializedWorker()
	absent := strings.Repeat("5", 40)
	gittest.Run(t, task.WorkspaceRoot, "update-index", "--cacheinfo", "160000,"+absent+",library")
	gittest.Run(t, task.WorkspaceRoot, emptyCommit...)
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	record := f.land(task, false)
	want := checkpoint.MissingCommit{Repository: layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "library"}, Commit: absent}
	if len(record.MissingCommits) != 1 || record.MissingCommits[0] != want {
		t.Fatalf("missing commits %+v, want %+v", record.MissingCommits, want)
	}
}

// Commits in a folder of dependencies are no change of any file. The round still ends with a
// checkpoint that names them, and the only folder that has them stays.
func TestCommitsInALeftOutFolderAloneAreNamedAndStay(t *testing.T) {
	f := newEngineFixture(t)
	gittest.InitCommit(t, f.project, "source")
	task := f.claimMaterializedWorker()
	makeRepository(t, filepath.Join(task.WorkspaceRoot, "node_modules", "one"))
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	if unsaved := f.checkpointOf(task).PrivateGit.Unsaved; len(unsaved) != 1 || unsaved[0].Path.Rel != "node_modules" {
		t.Fatalf("unsaved repositories %+v", unsaved)
	}
	err := f.engine.Workspace.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot})
	if !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("the folder with the only copy may go: %v", err)
	}
}
