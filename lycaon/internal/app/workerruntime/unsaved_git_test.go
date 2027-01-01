package workerruntime

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// unsavedNotices keeps what each round's end was told about changes that were not saved.
type unsavedNotices struct{ causes []*worker.UnsavedChangesError }

func (n *unsavedNotices) RenderExecuteFailure(err error) api.WorkerFailure {
	if cause, ok := errors.AsType[*worker.UnsavedChangesError](err); ok {
		n.causes = append(n.causes, cause)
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

// A stopped or failed round whose Git state cannot be saved keeps its files and its commits, and says
// where both are.
func TestAnEndedRoundWithUnsavedGitNamesWhereItsWorkIs(t *testing.T) {
	commit := []string{"-c", "user.name=Worker", "-c", "user.email=worker@example.com", "commit", "--allow-empty", "-m", "record decision"}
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
						// The worker's first Git command makes its repository.
						_, err := f.git.InitRepo(t.Context(), f.liveView(task.WorkspaceRoot).ViewID, ".")
						testutil.FailErr(t, "make the worker's repository", err)
						found, err := filepath.Glob(filepath.Join(enginepaths.PrivateGitDirUnder(f.engine.BranchRoot), "views", "*", "private-git", "*", ".git"))
						if err != nil || len(found) != 1 {
							t.Fatalf("private repositories %q, %v", found, err)
						}
						repository = found[0]
						gittest.Run(t, f.project, append([]string{"--git-dir", repository}, commit...)...)
						if edits {
							mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
						}
					} else {
						task = f.claimMaterializedWorker()
						repository = filepath.Join(task.WorkspaceRoot, ".git")
						gittest.Run(t, task.WorkspaceRoot, commit...)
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
					if len(notices.causes) != 1 {
						t.Fatalf("the round's end was told %d times", len(notices.causes))
					}
					folder := notices.causes[0].Folder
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
