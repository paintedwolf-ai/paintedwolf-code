//go:build darwin || linux

package workerruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// fillVolume writes until the volume refuses another byte. Each size stops at ENOSPC, so what
// remains free is smaller than the smallest allocation the filesystem will make.
func fillVolume(t *testing.T, dir, prefix string) {
	t.Helper()
	testutil.FailErr(t, "fill dir", os.MkdirAll(dir, 0o755))
	chunk := make([]byte, 1<<20)
	for i := 0; len(chunk) > 0; chunk = chunk[:len(chunk)/2] {
		for ; ; i++ {
			err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d", prefix, i)), chunk, 0o644)
			if errors.Is(err, syscall.ENOSPC) {
				break
			}
			testutil.FailErr(t, "fill volume", err)
		}
		i++
	}
}

// A real volume with no free blocks, through the production cancel path.
func TestCancelFinishesOnAFullVolume(t *testing.T) {
	if ranInOwnMountNamespace(t) {
		return
	}
	t.Run("database_elsewhere", func(t *testing.T) {
		f := newEngineFixture(t)
		// Branches must stay at their installation path, so the volume is mounted there and the
		// coordinator keeps its state on it too, as it shares a volume with branches in production.
		volume := enginepaths.WorkerBranchesRootUnder(f.dataRoot)
		testutil.FailErr(t, "mount point", os.MkdirAll(volume, 0o755))
		mountSmallVolume(t, volume)
		f.stateRoot = filepath.Join(volume, "state")
		f.boot()
		assertCanceledAndRetained(t, f, claimAndFill(t, f, volume), volume)
	})
	t.Run("placed_worker", func(t *testing.T) {
		volume, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve mount point", err)
		mountSmallVolume(t, volume)
		project := filepath.Join(volume, "project")
		testutil.FailErr(t, "create project", os.Mkdir(project, 0o700))
		f := restartFixture(t, project)
		task := f.claimMaterializedWorker()
		if enginepaths.WorkerPlacementFolderOf(task.WorkspaceRoot) == "" || !strings.HasPrefix(task.WorkspaceRoot, volume+string(os.PathSeparator)) {
			t.Fatalf("worker not placed on the small disk: %s", task.WorkspaceRoot)
		}
		fillWorkerDisk(t, task, volume)
		testutil.FailErr(t, "cancel placed worker", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
		assertStoppedBranch(t, f, task)
		testutil.FailErr(t, "make room", os.Remove(filepath.Join(volume, "other")))
		testutil.FailErr(t, "restart", f.boot().RecoverWorkerViews(t.Context()))
		assertStoppedBranch(t, f, task)
	})
	t.Run("database_on_the_volume", func(t *testing.T) {
		volume := filepath.Join(t.TempDir(), "volume")
		testutil.FailErr(t, "mount point", os.Mkdir(volume, 0o755))
		mountSmallVolume(t, volume)
		f := newEngineFixtureOn(t, testdbfixture.OpenPath(t, filepath.Join(volume, "store.db")))
		task := claimAndFill(t, f, volume)

		// An empty write-ahead log leaves no slack, so the very first cancellation write is refused.
		_, err := f.database.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
		testutil.FailErr(t, "truncate write-ahead log", err)
		fillVolume(t, filepath.Join(task.WorkspaceRoot, "filled"), "after-checkpoint")
		_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = created_at WHERE id = ?`, task.ID)
		if !db.IsDiskFull(err) {
			t.Fatalf("database write on the full volume: %v", err)
		}
		assertCanceledAndRetained(t, f, task, volume)
	})
	t.Run("database_on_the_volume_with_no_reserve_left", func(t *testing.T) {
		volume := filepath.Join(t.TempDir(), "volume")
		testutil.FailErr(t, "mount point", os.Mkdir(volume, 0o755))
		mountSmallVolume(t, volume)
		f := newEngineFixtureOn(t, testdbfixture.OpenPath(t, filepath.Join(volume, "store.db")))
		task := claimAndFill(t, f, volume)
		_, err := f.database.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
		testutil.FailErr(t, "truncate write-ahead log", err)
		if !f.engine.Workspace.ReleaseSpaceReserve() {
			t.Fatal("the coordinator set no reserve aside")
		}
		fillVolume(t, filepath.Join(task.WorkspaceRoot, "filled"), "reserve-gone")

		if err := f.engine.Queue.Cancel(t.Context(), task.ID, nil); !db.IsDiskFull(err) {
			t.Fatalf("cancel with nothing left to free: %v", err)
		}
		if got, ok, err := f.engine.Tasks.ReadTask(t.Context(), task.ID); err != nil || !ok || got.Status.IsTerminal() {
			t.Fatalf("expected an unsettled job: %+v err=%v", got, err)
		}
		if got := f.readBranch(task.WorkspaceRoot, "app.txt"); got != "unpromoted edit\n" {
			t.Fatalf("tree lost work: %q", got)
		}
		// Closing the store writes too.
		testutil.FailErr(t, "free the volume", os.RemoveAll(filepath.Join(task.WorkspaceRoot, "filled")))
	})
}

func claimAndFill(t *testing.T, f *engineFixture, volume string) *api.WorkerTask {
	t.Helper()
	task := f.claimMaterializedWorker()
	fillWorkerDisk(t, task, volume)
	return task
}

func fillWorkerDisk(t *testing.T, task *api.WorkerTask, volume string) {
	t.Helper()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	testutil.FailErr(t, "occupy unrelated space", os.WriteFile(filepath.Join(volume, "other"), make([]byte, 2<<20), 0o600))
	fillVolume(t, filepath.Join(task.WorkspaceRoot, "filled"), "first")
	if err := os.WriteFile(filepath.Join(volume, "probe"), []byte("x"), 0o644); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("volume is not full: %v", err)
	}
}

func assertCanceledAndRetained(t *testing.T, f *engineFixture, task *api.WorkerTask, volume string) {
	t.Helper()
	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	got, ok := f.engine.Tasks.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.Result == nil || got.Result.ChangeReport == nil {
		t.Fatalf("cancel: %+v", got)
	}
	assertStoppedBranch(t, f, task)
	if got.MergeStatus == api.WorkerMergeStatusPending {
		t.Fatal("offered a checkpoint from the cancellation reserve")
	}
	if got := retainedFile(t, onlyRecord(t, f.engine, task.ID), "app.txt"); got != "unpromoted edit\n" {
		t.Fatalf("retained %q", got)
	}

	// Make room outside the worker tree. Its filler is also held by quarantine.
	testutil.FailErr(t, "free space", os.Remove(filepath.Join(volume, "other")))
	f.boot()
	testutil.FailErr(t, "recover worker views", f.engine.RecoverWorkerViews(t.Context()))
	_, err := f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
	testutil.FailErr(t, "reopen project", err)
	assertStoppedBranch(t, f, task)
	writeTreeFile(t, task.WorkspaceRoot, "continued.txt", "next edit")
	if records, err := f.engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 1 {
		t.Fatalf("records after restart %+v err=%v", records, err)
	}
}
