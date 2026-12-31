package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFolderSettlement(t *testing.T) {
	for _, kind := range []string{"copy", "mount"} {
		for _, end := range []string{"complete", "stop", "fail"} {
			for _, edit := range []string{"clean", "changed"} {
				t.Run(kind+"/"+end+"/"+edit, func(t *testing.T) {
					ctx := t.Context()
					f := newEngineFixture(t)
					var task *api.WorkerTask
					if kind == "mount" {
						task = f.claimMountedWorker()
						journalFromBranch(f, task)
					} else {
						task = f.claimDefaultWorker()
					}
					root := task.WorkspaceRoot
					if edit == "changed" {
						if kind == "mount" {
							mutate(t, f.liveView(root), "worker change\n")
						} else {
							testutil.FailErr(t, "edit copy", os.WriteFile(filepath.Join(root, "app.txt"), []byte("worker change\n"), 0o644))
						}
					}
					switch end {
					case "complete":
						won, err := f.engine.Queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
						if err != nil || !won {
							t.Fatalf("complete worker: won=%v err=%v", won, err)
						}
					case "fail":
						won, err := f.engine.Queue.Fail(ctx, task, os.ErrInvalid)
						if err != nil || !won {
							t.Fatalf("fail worker: won=%v err=%v", won, err)
						}
					case "stop":
						testutil.FailErr(t, "stop worker", f.engine.Queue.Cancel(ctx, task.ID, nil))
					}
					got, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
					if err != nil || !ok || !got.Status.IsTerminal() {
						t.Fatalf("worker settlement: %+v, %v", got, err)
					}
					if edit == "changed" {
						_, id, err := workspace.ReadBranchCheckpoint(root)
						if err != nil || id == "" || got.MergeStatus != api.WorkerMergeStatusPending || got.WorkspaceRoot != root {
							t.Fatalf("changed work: checkpoint=%q merge=%q folder=%q err=%v", id, got.MergeStatus, got.WorkspaceRoot, err)
						}
						return
					}
					for _, path := range []string{root, enginepaths.MetaDirForBranchRoot(root)} {
						if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("clean worker path %s remains: %v", path, err)
						}
					}
					if got.WorkspaceRoot != "" {
						t.Errorf("clean worker still owns %s", got.WorkspaceRoot)
					}
				})
			}
		}
	}
}

func TestCancelCapturesModeAfterPublication(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{true: "restart", false: "direct"}[restart], func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			task := f.claimDefaultWorker()
			root := task.WorkspaceRoot
			path := filepath.Join(root, "app.txt")
			testutil.FailErr(t, "edit", os.WriteFile(path, []byte("published"), 0o644))
			first, err := workspace.PublishBranchCheckpoint(ctx, f.stateRoot, root)
			testutil.FailErr(t, "publish", err)
			if first == "" {
				t.Fatal("missing publication")
			}
			testutil.FailErr(t, "change mode", os.Chmod(path, 0o751))
			if restart {
				testutil.FailErr(t, "settle", f.engine.Workspace.SettleBranchRuntime(ctx, root, nil).Report())
				testutil.FailErr(t, "restart", f.boot().RecoverWorkerViews(ctx))
			}
			testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(ctx, task.ID, nil))
			got, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
			if err != nil || !ok || got.Status != api.WorkerStatusCanceled || got.WorkspaceRoot != root {
				t.Fatalf("canceled job: %+v err=%v", got, err)
			}
			_, id, err := workspace.ReadBranchCheckpoint(root)
			if err != nil || id == "" || id == first {
				t.Fatalf("mode change not published: first=%s final=%s err=%v", first, id, err)
			}
			m, err := checkpointStore(f).LoadManifest(id)
			testutil.FailErr(t, "read canceled changes", err)
			for _, entry := range m.Entries {
				if entry.Path == primaryPath && entry.Final.Mode.Perm() == 0o751 {
					return
				}
			}
			t.Fatalf("missing executable mode: %+v", m.Entries)
		})
	}
}

func TestDispositionCoversOnlyPublishedWork(t *testing.T) {
	for _, status := range []string{"merged", "rejected"} {
		for _, restart := range []string{"direct", "restart"} {
			for _, edit := range []string{"published", "later", "mode", "reverted", "deleted", "link", "swap", "missing-log", "unreadable", "mount-point"} {
				t.Run(status+"/"+restart+"/"+edit, func(t *testing.T) {
					checkDisposedWork(t, status, restart == "restart", edit)
				})
			}
		}
	}
}

func checkDisposedWork(t *testing.T, status string, restart bool, edit string) {
	ctx := t.Context()
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	root := task.WorkspaceRoot
	view := f.liveView(root)
	mutate(t, view, "published\n")
	other := layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "keep.txt"}
	link := layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "ref"}
	if edit == "link" {
		_, err := view.Core.Symlink("app.txt", link)
		testutil.FailErr(t, "publish link", err)
	}
	if edit == "swap" {
		_, err := view.Core.WriteFile(other, []byte("other\n"), 0o644)
		testutil.FailErr(t, "publish other", err)
	}
	journalFromBranch(f, task)
	won, err := f.engine.Queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete worker: won=%v err=%v", won, err)
	}
	switch edit {
	case "later":
		mutate(t, view, "unpublished\n")
	case "mode":
		_, err = view.Core.SetAttr(primaryPath, layeredfs.SetAttrRequest{Mode: new(os.FileMode(0o755))})
	case "reverted":
		mutate(t, view, "trunk\n")
	case "deleted":
		err = view.Core.Unlink(primaryPath, false)
	case "link":
		testutil.FailErr(t, "remove link", view.Core.Unlink(link, false))
		_, err = view.Core.Symlink("keep.txt", link)
	case "swap":
		mutate(t, view, "other\n")
		_, err = view.Core.WriteFile(other, []byte("published\n"), 0o644)
	}
	testutil.FailErr(t, "late change", err)
	if restart || edit == "missing-log" || edit == "unreadable" || edit == "mount-point" {
		testutil.FailErr(t, "disconnect", f.engine.Workspace.SettleBranchRuntime(ctx, root, nil).Report())
	}
	switch edit {
	case "missing-log":
		err = os.Remove(filepath.Join(view.BackingDir, "journal", "working.log"))
	case "unreadable":
		work := filepath.Join(view.BackingDir, "working")
		err = os.Chmod(work, 0)
		t.Cleanup(func() { testutil.FailErr(t, "restore access", os.Chmod(work, 0o700)) })
	case "mount-point":
		err = os.WriteFile(filepath.Join(root, "mine"), []byte("independent"), 0o600)
	}
	testutil.FailErr(t, "change disconnected folder", err)
	_, err = f.database.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = ? WHERE id = ?", status, task.ID)
	testutil.FailErr(t, "record disposition", err)
	if restart {
		testutil.FailErr(t, "restart", f.boot().RecoverWorkerViews(ctx))
	}
	releaseErr := f.engine.Promotions.ReleaseDisposedBranch(ctx, task.ID, f.engine.Workspace)
	current, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
	if err != nil || !ok {
		t.Fatalf("read disposed worker: %v", err)
	}
	_, statErr := os.Lstat(view.BackingDir)
	if edit == "published" {
		if releaseErr != nil || current.WorkspaceRoot != "" || !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("published folder %q remains: %v, %v", current.WorkspaceRoot, releaseErr, statErr)
		}
		return
	}
	if releaseErr == nil || current.WorkspaceRoot != root || statErr != nil {
		t.Fatalf("released later edit: folder=%q err=%v backing=%v", current.WorkspaceRoot, releaseErr, statErr)
	}
	if edit == "later" && !quarantineHolds(t, view.BackingDir, "unpublished\n") {
		t.Fatal("missing later edit in backing")
	}
	if edit == "mount-point" {
		body, err := os.ReadFile(filepath.Join(root, "mine"))
		if err != nil || string(body) != "independent" {
			t.Fatalf("lost file at disconnected mount: %q, %v", body, err)
		}
	}
}
