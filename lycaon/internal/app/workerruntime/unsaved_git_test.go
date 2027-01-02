package workerruntime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// unsavedNotices keeps what each round's end was told about changes that were not saved.
type unsavedNotices struct{ causes []*worker.UnsavedChangesError }

func (n *unsavedNotices) RenderExecuteFailure(err error) api.WorkerFailure {
	if cause, ok := errors.AsType[*worker.UnsavedChangesError](err); ok {
		n.causes = append(n.causes, cause)
		return api.WorkerFailure{Message: "not saved, in " + cause.Files.Folder}
	}
	return api.WorkerFailure{Message: "not saved"}
}

// closeGitStore refuses every write to the store that keeps a checkpoint's Git objects.
func (f *engineFixture) closeGitStore() {
	f.t.Helper()
	root := privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(f.engine.BranchRoot))
	var dirs []string
	testutil.FailErr(f.t, "list the Git store", filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	}))
	for _, dir := range dirs {
		testutil.FailErr(f.t, "close "+dir, os.Chmod(dir, 0o500))
		f.t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
}

// heldFile reports whether a file below folder has the name or, when that is empty, the content.
func heldFile(t *testing.T, folder, name, content string) bool {
	t.Helper()
	found := false
	testutil.FailErr(t, "search "+folder, filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		if name != "" {
			found = found || entry.Name() == name
			return nil
		}
		raw, err := os.ReadFile(path)
		found = found || string(raw) == content
		return err
	}))
	return found
}

var emptyCommit = []string{"-c", "user.name=Worker", "-c", "user.email=worker@example.com", "commit", "--allow-empty", "-m", "record decision"}

// mountedRepository makes the worker's only private repository, as its first Git command in rel does,
// and puts it where a real mount keeps it: beside the view's records and not in the worker's folder.
func (f *engineFixture) mountedRepository(task *api.WorkerTask, rel string) string {
	f.t.Helper()
	view := f.liveView(task.WorkspaceRoot)
	testutil.FailErr(f.t, "show the repository's folder", os.MkdirAll(filepath.Join(task.WorkspaceRoot, rel), 0o755))
	_, err := f.git.InitRepo(f.t.Context(), view.ViewID, rel)
	testutil.FailErr(f.t, "make the worker's repository", err)

	records, err := filepath.Glob(filepath.Join(enginepaths.PrivateGitDirUnder(f.engine.BranchRoot), "views", view.ViewID, "repo-state", "*.json"))
	if err != nil || len(records) != 1 {
		f.t.Fatalf("repository records %q, %v", records, err)
	}
	raw, err := os.ReadFile(records[0])
	testutil.FailErr(f.t, "read the repository's record", err)
	var record map[string]any
	testutil.FailErr(f.t, "decode the repository's record", json.Unmarshal(raw, &record))
	key := strings.TrimSuffix(filepath.Base(records[0]), ".json")
	dir := filepath.Join(f.git.RepositoriesDir(view.ViewID), key, ".git")
	testutil.FailErr(f.t, "make the repository's place", os.MkdirAll(filepath.Dir(dir), 0o755))
	testutil.FailErr(f.t, "place the repository", os.Rename(filepath.Join(task.WorkspaceRoot, rel, ".git"), dir))
	record["private_git_dir"] = dir
	raw, err = json.Marshal(record)
	testutil.FailErr(f.t, "encode the repository's record", err)
	testutil.FailErr(f.t, "write the repository's record", os.WriteFile(records[0], raw, 0o600))

	root := view.Roots[0]
	testutil.FailErr(f.t, "bind the view to its repository", f.git.MountedClaimWithBinding(privategit.MountedViewBinding{
		ViewID: view.ViewID, WorkerID: task.ID, RootID: root.RootID, TrunkDir: root.SourcePath, MountPath: root.WorkspacePath,
		BranchDir: task.WorkspaceRoot, Core: view.Core, Mounted: true, MountID: "fixture:" + view.ViewID, Active: true,
	}))
	return dir
}

// A stopped or failed round whose Git state cannot be saved keeps its files and its commits, and says
// where both are.
func TestAnEndedRoundWithUnsavedGitNamesWhereItsWorkIs(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		for _, end := range []string{"stopped", "failed"} {
			for _, edits := range []bool{true, false} {
				name := kind + "/" + end
				if !edits {
					name += "/only git"
				}
				t.Run(name, func(t *testing.T) {
					if os.Geteuid() == 0 {
						t.Skip("root writes to a closed folder")
					}
					f := newEngineFixture(t)
					gittest.InitCommit(t, f.project, "source")
					notices := &unsavedNotices{}
					f.engine.Queue.SetFailureRenderer(notices)
					var task *api.WorkerTask
					var repository string
					if kind == "mounted" {
						task = f.claimMountedWorker()
						repository = f.mountedRepository(task, ".")
						gittest.Run(t, f.project, append([]string{"--git-dir", repository}, emptyCommit...)...)
						if edits {
							mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
						}
					} else {
						task = f.claimMaterializedWorker()
						repository = filepath.Join(task.WorkspaceRoot, ".git")
						gittest.Run(t, task.WorkspaceRoot, emptyCommit...)
						if edits {
							writeTreeFile(t, task.WorkspaceRoot, "app.txt", "edit\n")
						}
					}
					f.giveParentSession(task)
					oid := strings.TrimSpace(gittest.Run(t, f.project, "--git-dir", repository, "rev-parse", "HEAD"))
					f.closeGitStore()

					if end == "stopped" {
						testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
					} else {
						won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
						if err != nil || !won {
							t.Fatalf("fail: won=%t err=%v", won, err)
						}
					}

					got, _ := f.engine.Tasks.Get(task.ID)
					if got.MergeStatus == api.WorkerMergeStatusPending || got.Result == nil || got.Result.ChangeReport == nil || !got.Result.ChangeReport.ChangesInRecoveryFolder {
						t.Fatalf("merge status %q, result %+v", got.MergeStatus, got.Result)
					}
					if len(notices.causes) == 0 {
						t.Fatalf("the round's end was told nothing")
					}
					// A failed mounted round is told again once its changes have moved.
					folder := notices.causes[len(notices.causes)-1].Files.Folder
					if !heldFile(t, folder, oid[2:], "") {
						t.Errorf("the commit is not in %s", folder)
					}
					if edits && !heldFile(t, folder, "", "edit\n") {
						t.Errorf("the edit is not in %s", folder)
					}
				})
			}
		}
	}
}

// A first round has no checkpoint to compare with. Its commits are kept in whichever repository they
// were made, also when the engine that served the worker is gone.
func TestAFirstRoundsCommitsAreKeptInEveryRepository(t *testing.T) {
	for _, repo := range []string{".", "library"} {
		for _, end := range []string{"stopped", "restarted"} {
			t.Run(repo+"/"+end, func(t *testing.T) {
				f := newEngineFixture(t)
				gittest.InitCommit(t, f.project, "source")
				writeTreeFile(t, f.project, "library/code.txt", "library\n")
				gittest.InitCommit(t, filepath.Join(f.project, "library"), "library source")
				f.losePublications()
				task := f.claimMountedWorker()
				repository := f.mountedRepository(task, repo)
				gittest.Run(t, f.project, append([]string{"--git-dir", repository}, emptyCommit...)...)
				oid := strings.TrimSpace(gittest.Run(t, f.project, "--git-dir", repository, "rev-parse", "HEAD"))

				if end == "stopped" {
					testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
				} else {
					testutil.FailErr(t, "restart", f.boot().RecoverWorkerViews(t.Context()))
				}
				if record := onlyRecord(t, f.engine, task.ID); !heldFile(t, record.QuarantineDir, oid[2:], "") {
					t.Fatalf("the commit is not in %s", record.QuarantineDir)
				}
			})
		}
	}
}

// A worker that made no repository leaves nothing of one to keep.
func TestAFirstRoundWithoutChangesLeavesNoRecord(t *testing.T) {
	f := newEngineFixture(t)
	gittest.InitCommit(t, f.project, "source")
	task := f.claimMountedWorker()
	f.mountedRepository(task, ".")
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	records, err := f.engine.Recovery.ListInterruptedRecords(task.ID)
	if err != nil || len(records) != 0 {
		t.Fatalf("records of an unchanged round: %+v, %v", records, err)
	}
}

// Git state that cannot be read would meet every later try with the same error, so the cancel keeps
// the work whole and ends.
func TestUnreadableGitDoesNotStopACancel(t *testing.T) {
	damage := map[string]func(t *testing.T, f *engineFixture) *api.WorkerTask{
		"copied/damaged record": func(t *testing.T, f *engineFixture) *api.WorkerTask {
			task := f.claimMaterializedWorker()
			record := filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), enginepaths.WorkerGit.Name())
			testutil.FailErr(t, "damage the record", os.WriteFile(record, []byte("{"), 0o600))
			return task
		},
		"copied/repository replaced by a file": func(t *testing.T, f *engineFixture) *api.WorkerTask {
			task := f.claimMaterializedWorker()
			testutil.FailErr(t, "remove the repository", os.RemoveAll(filepath.Join(task.WorkspaceRoot, ".git")))
			writeTreeFile(t, task.WorkspaceRoot, ".git", "gitdir: elsewhere\n")
			return task
		},
		"mounted/first round": func(t *testing.T, f *engineFixture) *api.WorkerTask {
			task := f.claimMountedWorker()
			testutil.FailErr(t, "damage HEAD", os.WriteFile(filepath.Join(f.mountedRepository(task, "."), "HEAD"), []byte("?"), 0o600))
			return task
		},
		"mounted/after a checkpoint": func(t *testing.T, f *engineFixture) *api.WorkerTask {
			task := f.claimMountedWorker()
			f.publish(task, f.liveView(task.WorkspaceRoot), "earlier")
			testutil.FailErr(t, "damage HEAD", os.WriteFile(filepath.Join(f.mountedRepository(task, "."), "HEAD"), []byte("?"), 0o600))
			return task
		},
	}
	for name, prepare := range damage {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			gittest.InitCommit(t, f.project, "source")
			task := prepare(t, f)
			if strings.HasPrefix(name, "mounted") {
				mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
			} else {
				writeTreeFile(t, task.WorkspaceRoot, "app.txt", "edit\n")
			}

			testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

			if got, _ := f.engine.Tasks.Get(task.ID); got.Status != api.WorkerStatusCanceled {
				t.Fatalf("status %s", got.Status)
			}
			record := onlyRecord(t, f.engine, task.ID)
			if !record.UnknownScope || !heldFile(t, record.QuarantineDir, "", "edit\n") {
				t.Fatalf("record %+v does not keep the work whole", record)
			}
		})
	}
}

// A working folder that is gone would be gone at every later try too, so the cancel records that and
// ends. One that is no folder is kept as it is.
func TestALostWorkingFolderDoesNotStopACancel(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			view := f.liveView(task.WorkspaceRoot)
			mutate(t, view, "edit\n")
			testutil.FailErr(t, "lose the working folder", os.RemoveAll(view.BackingDir))
			if replaced {
				testutil.FailErr(t, "replace the working folder", os.WriteFile(view.BackingDir, []byte("not a folder\n"), 0o600))
			}

			testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

			if got, _ := f.engine.Tasks.Get(task.ID); got.Status != api.WorkerStatusCanceled {
				t.Fatalf("status %s", got.Status)
			}
			record := onlyRecord(t, f.engine, task.ID)
			if !record.UnknownScope || replaced != heldFile(t, record.QuarantineDir, "", "not a folder\n") {
				t.Fatalf("record %+v", record)
			}
		})
	}
}

// A working folder on a volume that is away is not lost. The worker stays until the volume is back.
func TestACancelWaitsForAWorkingFolderThatIsOutOfReach(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "edit\n")
	volume := filepath.Dir(view.BackingDir)
	testutil.FailErr(t, "take the volume away", os.Rename(volume, volume+".away"))

	_, err := f.engine.Recovery.CancelAndRelease(t.Context(), recovery.CancelReleaseRequest{
		WorkerID: task.ID, ViewID: view.ViewID, View: view, Adapter: f.bound.LinuxAdapter,
	})
	if !errors.Is(err, layeredfs.ErrBackingUnavailable) {
		t.Fatalf("release without the volume = %v", err)
	}
	if err := f.engine.Queue.Cancel(t.Context(), task.ID, nil); err == nil {
		t.Fatal("the worker ended without its working folder")
	}
	if got, _ := f.engine.Tasks.Get(task.ID); got.Status.IsTerminal() {
		t.Fatalf("status %s", got.Status)
	}

	testutil.FailErr(t, "bring the volume back", os.Rename(volume+".away", volume))
	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	checkEditKept(t, f, task)
}

// The records of a working folder can be written again, so its files are kept under their names.
func TestACancelKeepsFilesWhoseRecordsAreGone(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "edit\n")
	testutil.FailErr(t, "lose the records", os.RemoveAll(filepath.Join(view.BackingDir, "journal")))

	testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	checkEditKept(t, f, task)
}

// checkEditKept expects the worker's edit of app.txt in its checkpoint or in its recovery folder.
func checkEditKept(t *testing.T, f *engineFixture, task *api.WorkerTask) {
	t.Helper()
	got, _ := f.engine.Tasks.Get(task.ID)
	if got.Status != api.WorkerStatusCanceled {
		t.Fatalf("status %s", got.Status)
	}
	if _, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot); err == nil && id != "" {
		saved, err := checkpointStore(f).ReadEntryContent(id, primaryPath)
		if err != nil || string(saved) != "edit\n" {
			t.Fatalf("checkpoint holds %q, %v", saved, err)
		}
		return
	}
	record := onlyRecord(t, f.engine, task.ID)
	if record.UnknownScope || len(record.AffectedPaths) != 1 || record.AffectedPaths[0] != primaryPath || !heldFile(t, record.QuarantineDir, "", "edit\n") {
		t.Fatalf("record %+v", record)
	}
}

// The notice of a failed round is stored before its work moves. If the move fails then, the notice
// names a move that is still to come, and the next start makes it.
func TestAFailedMoveIsMadeAtTheNextStart(t *testing.T) {
	f := newEngineFixture(t)
	f.faults = func(phase recovery.TransitionPhase, at string) error {
		if phase == recovery.PhasePublication || phase == recovery.PhaseRelease && at == "cancel_start" {
			return errors.New("the volume is busy")
		}
		return nil
	}
	f.boot()
	task := f.claimMountedWorker()
	f.giveParentSession(task)
	notices := &unsavedNotices{}
	f.engine.Queue.SetFailureRenderer(notices)
	mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
	won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	if err != nil || !won {
		t.Fatalf("fail: won=%t err=%v", won, err)
	}
	if len(notices.causes) != 1 || notices.causes[0].Files.Place != workspace.FilesMounted || notices.causes[0].Continues {
		t.Fatalf("told %+v", notices.causes)
	}
	folder := notices.causes[0].Files.Folder
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the move that failed left %s: %v", folder, err)
	}

	f.faults = nil
	testutil.FailErr(t, "restart", f.boot().RecoverWorkerViews(t.Context()))
	if !heldFile(t, folder, "", "edit\n") {
		t.Fatalf("the edit is not in %s", folder)
	}
}
