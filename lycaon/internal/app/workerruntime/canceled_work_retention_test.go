package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// claimMaterializedWorker takes the ordinary claim path with the copy adapter selected.
func (f *engineFixture) claimMaterializedWorker() *api.WorkerTask {
	f.t.Helper()
	ctx := f.t.Context()
	f.bindWorkspace(materializedSelector())
	_, err := f.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(f.t, "enqueue", err)
	claimed, err := f.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(f.t, "claim next", err)
	claimed, err = f.engine.Queue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(f.t, "claim branch", err)
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(claimed.WorkspaceRoot))
	testutil.FailErr(f.t, "job meta", err)
	if meta.PreparationKind == adapter.PreparationMounted {
		f.t.Fatalf("expected a materialized tree: %+v", meta)
	}
	return claimed
}

func writeTreeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(content), 0o644))
}

func retainedFile(t *testing.T, record recovery.InterruptedWorkingRecord, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read retained "+rel, err)
	return string(raw)
}

func retainedAbsent(t *testing.T, record recovery.InterruptedWorkingRecord, rel string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s must not be retained: %v", rel, err)
	}
}

func onlyRecord(t *testing.T, engine *Runtime, jobID string) recovery.InterruptedWorkingRecord {
	t.Helper()
	records, err := engine.Recovery.ListInterruptedRecords(jobID)
	testutil.FailErr(t, "interrupted records", err)
	if len(records) != 1 {
		t.Fatalf("interrupted records %+v", records)
	}
	return records[0]
}

func TestCancelKeepsTheMaterializedBranchAndItsInterruptedFiles(t *testing.T) {
	f := newEngineFixture(t)
	writeTreeFile(t, f.project, "gone.txt", "deleted by the worker\n")
	writeTreeFile(t, f.project, "dir/inner.txt", "under a replaced directory\n")
	writeTreeFile(t, f.project, "esc/inner.txt", "under a directory replaced by a link\n")
	writeTreeFile(t, f.project, "pipe", "replaced by a pipe\n")
	outside := t.TempDir()
	writeTreeFile(t, outside, "inner.txt", "outside the tree\n")

	task := f.claimMaterializedWorker()
	root := task.WorkspaceRoot
	writeTreeFile(t, root, "app.txt", "unpromoted edit\n")
	writeTreeFile(t, root, "new/deep/file.txt", "unpromoted new file\n")
	writeTreeFile(t, root, "unreadable.txt", "worker removed its read bit\n")
	testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(root, "unreadable.txt"), 0))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(root, "gone.txt")))
	testutil.FailErr(t, "drop dir", os.RemoveAll(filepath.Join(root, "dir")))
	writeTreeFile(t, root, "dir", "file over a directory\n")
	testutil.FailErr(t, "drop esc", os.RemoveAll(filepath.Join(root, "esc")))
	testutil.FailErr(t, "link esc", os.Symlink(outside, filepath.Join(root, "esc")))
	testutil.FailErr(t, "link", os.Symlink("app.txt", filepath.Join(root, "link")))
	testutil.FailErr(t, "empty folder", os.Mkdir(filepath.Join(root, "empty"), 0o755))
	testutil.FailErr(t, "folder of pipes", os.Mkdir(filepath.Join(root, "pipes"), 0o755))
	testutil.FailErr(t, "make pipe in a new folder", syscall.Mkfifo(filepath.Join(root, "pipes", "only"), 0o600))
	testutil.FailErr(t, "drop pipe", os.Remove(filepath.Join(root, "pipe")))
	testutil.FailErr(t, "make pipe", syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))

	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	assertStoppedBranch(t, f, task)
	record := onlyRecord(t, f.engine, task.ID)
	if record.InterruptedPhase != recovery.PhaseRelease || record.InterruptedOp != "cancel" || record.UnknownScope {
		t.Fatalf("record %+v", record)
	}
	unreadable, err := os.Lstat(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "unreadable.txt"))
	testutil.FailErr(t, "stat unreadable", err)
	if unreadable.Mode().Perm() != 0 {
		t.Fatalf("mode not kept: %v", unreadable.Mode())
	}
	testutil.FailErr(t, "reopen unreadable", os.Chmod(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "unreadable.txt"), 0o600))
	for rel, want := range map[string]string{
		"app.txt": "unpromoted edit\n", "new/deep/file.txt": "unpromoted new file\n",
		"unreadable.txt": "worker removed its read bit\n", "dir": "file over a directory\n",
	} {
		if got := retainedFile(t, record, rel); got != want {
			t.Fatalf("%s retained %q, want %q", rel, got, want)
		}
	}
	if target, err := os.Readlink(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "link")); err != nil || target != "app.txt" {
		t.Fatalf("retained link %q err=%v", target, err)
	}
	retainedAbsent(t, record, "keep.txt")
	retainedAbsent(t, record, "gone.txt")
	if target, err := os.Readlink(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "esc")); err != nil || target != outside {
		t.Fatalf("a link is retained as a link, not followed: %q err=%v", target, err)
	}
	for _, folder := range []string{"empty", "pipes"} {
		if info, err := os.Lstat(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, folder)); err != nil || !info.IsDir() {
			t.Fatalf("the folder %s was not kept: %v err=%v", folder, info, err)
		}
	}
	// Only the unreadable file could not be copied, and only the pipes are missing without being deleted.
	if want := []layeredfs.QualifiedPath{{RootID: fixtureRootID, Rel: "unreadable.txt"}}; !slices.Equal(record.LinkedPaths, want) {
		t.Fatalf("linked paths %+v, want %+v", record.LinkedPaths, want)
	}
	retainedAbsent(t, record, "pipe")
	if want := []layeredfs.QualifiedPath{{RootID: fixtureRootID, Rel: "pipe"}, {RootID: fixtureRootID, Rel: "pipes/only"}}; !slices.Equal(record.UnkeptPaths, want) {
		t.Fatalf("unkept paths %+v, want %+v", record.UnkeptPaths, want)
	}
	for _, rel := range []string{"app.txt", "gone.txt", "dir/inner.txt", "esc/inner.txt", "new/deep/file.txt", "link", "empty", "pipe", "pipes", "pipes/only"} {
		if !slices.Contains(record.AffectedPaths, layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: rel}) {
			t.Fatalf("%s missing from affected paths %+v", rel, record.AffectedPaths)
		}
	}
	if slices.Contains(record.AffectedPaths, layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "keep.txt"}) {
		t.Fatalf("an unchanged path is not affected: %+v", record.AffectedPaths)
	}
	inventory, err := f.engine.Recovery.LoadInventory()
	testutil.FailErr(t, "inventory", err)
	found := false
	for _, entry := range inventory.Entries {
		if entry.Bucket == recovery.BucketInterruptedWorkingData && entry.WorkerID == task.ID {
			found = entry.Path == record.QuarantineDir && entry.Bytes > 0
		}
	}
	if !found {
		t.Fatalf("inventory lacks the retained work: %+v", inventory.Entries)
	}
}

func assertStoppedBranch(t *testing.T, f *engineFixture, task *api.WorkerTask) {
	t.Helper()
	got, ok, err := f.engine.Tasks.ReadTask(t.Context(), task.ID)
	if err != nil || !ok || got.Status != api.WorkerStatusCanceled || got.WorkspaceRoot != task.WorkspaceRoot {
		t.Fatalf("canceled branch: %+v err=%v", got, err)
	}
	if body := f.readBranch(got.WorkspaceRoot, "app.txt"); body != "unpromoted edit\n" {
		t.Fatalf("canceled edit = %q", body)
	}
}

func TestCancelWithNoChangesRetainsNothing(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	if records, err := f.engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 0 {
		t.Fatalf("records %+v err=%v", records, err)
	}
	if _, err := os.Lstat(task.WorkspaceRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree survives cancellation: %v", err)
	}
}

// The overlay budget limits what review can seal. It must never make a cancel lose work or stick.
func TestCancelRetainsChangesPastTheOverlayBudget(t *testing.T) {
	f := newEngineFixture(t)
	f.losePublications()
	task := f.claimMaterializedWorker()
	const files = 10_001
	for i := range files {
		writeTreeFile(t, task.WorkspaceRoot, fmt.Sprintf("many/%d/f%d.txt", i%64, i), "x")
	}
	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	if record := onlyRecord(t, f.engine, task.ID); len(record.AffectedPaths) != files {
		t.Fatalf("retained %d paths, want %d", len(record.AffectedPaths), files)
	}
}

func assertRetentionBlocked(t *testing.T, f *engineFixture, task *api.WorkerTask, err error) {
	t.Helper()
	var blocked *recovery.RuntimeBlockedError
	var unresolved *recovery.UnresolvedSettlementError
	if !errors.As(err, &blocked) || !errors.As(err, &unresolved) {
		t.Fatalf("expected an unresolved settlement: %v", err)
	}
	if blocked.Report.Disposition != recovery.RuntimeUnresolved || blocked.Report.Reason != recovery.ReasonSalvageFailed {
		t.Fatalf("report %+v", blocked.Report)
	}
	if !unresolved.RetainedCustody || !slices.Contains(unresolved.RetainedStorageRefs, task.WorkspaceRoot) {
		t.Fatalf("unresolved %+v", unresolved)
	}
	if got, _ := f.engine.Tasks.Get(task.ID); got.Status.IsTerminal() {
		t.Fatalf("cancel committed over failed retention: %+v", got)
	}
	if got := f.readBranch(task.WorkspaceRoot, "app.txt"); got != "unpromoted edit\n" {
		t.Fatalf("tree lost work: %q", got)
	}
	if records, err := f.engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 0 {
		t.Fatalf("a failed retention must not report preserved work: %+v err=%v", records, err)
	}
}

func TestFailedRetentionKeepsTheTreeAndReportsUnresolvedThroughEveryCancelPath(t *testing.T) {
	for _, path := range []string{"queue_cancel", "run_stop"} {
		t.Run(path, func(t *testing.T) {
			f := newEngineFixture(t)
			diskFull := true
			f.writeHook = func(_, name string, _ []byte) error {
				if diskFull && strings.HasPrefix(name, "intr-") {
					return syscall.ENOSPC
				}
				return nil
			}
			f.losePublications()
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
			const runID = "run-under-stop"
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET workflow_run_id = ? WHERE id = ?`, runID, task.ID)
			testutil.FailErr(t, "bind run", err)
			cancel := func() error {
				if path == "queue_cancel" {
					return f.engine.Queue.Cancel(t.Context(), task.ID, nil)
				}
				return (&worker.RunStopService{Queue: f.engine.Queue, Tasks: f.engine.Tasks}).CancelWorkersByRunID(t.Context(), runID, "stop")
			}

			assertRetentionBlocked(t, f, task, cancel())

			diskFull = false
			testutil.FailErr(t, "retry", cancel())
			if got, _ := f.engine.Tasks.Get(task.ID); got.Status != api.WorkerStatusCanceled {
				t.Fatalf("retry: %+v", got)
			}
			if got := retainedFile(t, onlyRecord(t, f.engine, task.ID), "app.txt"); got != "unpromoted edit\n" {
				t.Fatalf("retained %q", got)
			}
			assertStoppedBranch(t, f, task)
		})
	}
}

// An exact base that may never return must not stop the cancel. Nothing can name the changes, so the
// whole tree is kept and says so.
func TestCancelWithNoUsableBaseRetainsTheWholeTreeWithUnknownScope(t *testing.T) {
	for name, breakBase := range map[string]func(*testing.T, string){
		"pristine tree missing": func(t *testing.T, root string) {
			testutil.FailErr(t, "remove pristine tree", os.RemoveAll(enginepaths.PristineTreeForBranchRoot(root)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
			breakBase(t, task.WorkspaceRoot)
			before, err := os.Lstat(filepath.Join(task.WorkspaceRoot, "keep.txt"))
			testutil.FailErr(t, "stat keep", err)

			testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

			assertStoppedBranch(t, f, task)
			record := onlyRecord(t, f.engine, task.ID)
			if !record.UnknownScope || record.InterruptedOp != "cancel" || len(record.AffectedPaths) != 0 {
				t.Fatalf("record %+v", record)
			}
			if raw, err := os.ReadFile(filepath.Join(record.QuarantineDir, "tree", "app.txt")); err != nil || string(raw) != "unpromoted edit\n" {
				t.Fatalf("retained %q err=%v", raw, err)
			}
			kept, err := os.Lstat(filepath.Join(record.QuarantineDir, "tree", "keep.txt"))
			testutil.FailErr(t, "stat retained keep", err)
			if os.SameFile(before, kept) {
				t.Fatal("the retained tree shares a file the worker folder can still change")
			}
		})
	}
}

// claimEarlierVersionWorker gives the worker a folder as releases before the pristine tree left it: a
// record without a selection, and its base in a separate baseline.
func (f *engineFixture) claimEarlierVersionWorker() *api.WorkerTask {
	f.t.Helper()
	task := f.claimMaterializedWorker()
	baseline, err := workspacebaseline.ID(testbaseline.Durable(f.t, fixtureRootID, f.database, task.ID, task.WorkspaceRoot))
	testutil.FailErr(f.t, "baseline identity", err)
	_, err = f.database.ExecContext(f.t.Context(), `UPDATE worker_jobs SET workspace_baseline_id = ? WHERE id = ?`, baseline, task.ID)
	testutil.FailErr(f.t, "record baseline", err)
	testutil.FailErr(f.t, "remove pristine tree", os.RemoveAll(enginepaths.PristineTreeForBranchRoot(task.WorkspaceRoot)))
	testutil.FailErr(f.t, "remove stat manifest", os.Remove(enginepaths.StatManifestForBranchRoot(task.WorkspaceRoot)))
	testbaseline.RecordBranch(f.t, fixtureRootID, f.project, task.WorkspaceRoot)
	return task
}

// Nothing of a pipe can be kept, so a record that does not name it reads as if the worker never made
// it, or as if it deleted the file the pipe replaced. A pipe can also lie where the project already had a
// folder, so no change implies it.
func TestTheRecordOfAStoppedWorkerNamesItsPipes(t *testing.T) {
	cancel := func(t *testing.T, f *engineFixture, task *api.WorkerTask) recovery.InterruptedWorkingRecord {
		testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
		return onlyRecord(t, f.engine, task.ID)
	}
	restart := func(t *testing.T, f *engineFixture, task *api.WorkerTask) recovery.InterruptedWorkingRecord {
		if report := f.boot().Recovery.RecoverWorkerRuntime(t.Context(), task.ID); report.Interrupted == nil {
			t.Fatalf("report %+v", report)
		}
		return onlyRecord(t, f.engine, task.ID)
	}
	for name, kind := range map[string]struct {
		claim   func(*engineFixture) *api.WorkerTask
		mounted bool
		stop    func(*testing.T, *engineFixture, *api.WorkerTask) recovery.InterruptedWorkingRecord
	}{
		"copied, canceled":                       {(*engineFixture).claimMaterializedWorker, false, cancel},
		"copied by an earlier version, canceled": {(*engineFixture).claimEarlierVersionWorker, false, cancel},
		"mounted, canceled":                      {(*engineFixture).claimMountedWorker, true, cancel},
		"mounted, engine restarted":              {(*engineFixture).claimMountedWorker, true, restart},
	} {
		for _, edited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, edited %v", name, edited), func(t *testing.T) {
				f := newEngineFixture(t)
				writeTreeFile(t, f.project, "old/inner.txt", "unchanged\n")
				writeTreeFile(t, f.project, "old/replaced", "replaced by a pipe\n")
				task := kind.claim(f)
				want := []layeredfs.QualifiedPath{{RootID: fixtureRootID, Rel: "old/pipe"}}
				if edited {
					want = append(want, layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "old/replaced"})
				}
				if kind.mounted {
					core := f.liveView(task.WorkspaceRoot).Core
					if edited {
						mutate(t, f.liveView(task.WorkspaceRoot), "unpromoted edit\n")
						testutil.FailErr(t, "remove", core.Unlink(want[1], false))
					}
					for _, pipe := range want {
						_, err := core.Mknod(pipe, os.ModeNamedPipe|0o600)
						testutil.FailErr(t, "make pipe", err)
					}
				} else {
					if edited {
						writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
						testutil.FailErr(t, "remove", os.Remove(filepath.Join(task.WorkspaceRoot, "old", "replaced")))
					}
					for _, pipe := range want {
						testutil.FailErr(t, "make pipe", syscall.Mkfifo(filepath.Join(task.WorkspaceRoot, pipe.Rel), 0o600))
					}
				}

				record := kind.stop(t, f, task)

				affected := slices.Clone(want)
				if edited && record.BaseCheckpointID != "" {
					// The cancel published the edit first, so the record has only what no checkpoint holds.
					if kept, err := checkpointStore(f).ReadEntryContent(record.BaseCheckpointID, primaryPath); err != nil || string(kept) != "unpromoted edit\n" {
						t.Fatalf("the checkpoint has %q, %v", kept, err)
					}
				} else if edited {
					affected = append(affected, primaryPath)
					if !quarantineHolds(t, record.QuarantineDir, "unpromoted edit\n") {
						t.Fatal("the edit was not kept")
					}
				}
				byPath := func(a, b layeredfs.QualifiedPath) int { return strings.Compare(a.Rel, b.Rel) }
				slices.SortFunc(affected, byPath)
				slices.SortFunc(record.UnkeptPaths, byPath)
				slices.SortFunc(record.AffectedPaths, byPath)
				if !slices.Equal(record.UnkeptPaths, want) || !slices.Equal(record.AffectedPaths, affected) || len(record.LinkedPaths) != 0 || record.UnknownScope {
					t.Fatalf("record %+v, want unkept %+v and affected %+v", record, want, affected)
				}
			})
		}
	}
}

func TestCancelNamesTheLinkedFilesOfATreeKeptWhole(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	unreadable := filepath.Join(task.WorkspaceRoot, "sub", "unreadable.txt")
	writeTreeFile(t, task.WorkspaceRoot, "sub/unreadable.txt", "worker removed its read bit\n")
	testutil.FailErr(t, "chmod", os.Chmod(unreadable, 0))
	testutil.FailErr(t, "make pipe", syscall.Mkfifo(filepath.Join(task.WorkspaceRoot, "pipe"), 0o600))
	testutil.FailErr(t, "remove pristine tree", os.RemoveAll(enginepaths.PristineTreeForBranchRoot(task.WorkspaceRoot)))
	before, err := os.Lstat(unreadable)
	testutil.FailErr(t, "stat unreadable", err)

	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	record := onlyRecord(t, f.engine, task.ID)
	kept, err := os.Lstat(filepath.Join(record.QuarantineDir, "tree", "sub", "unreadable.txt"))
	testutil.FailErr(t, "stat retained", err)
	if !record.UnknownScope || !os.SameFile(before, kept) {
		t.Fatalf("the unreadable file of a tree kept whole was not linked: %+v", record)
	}
	if !slices.Equal(record.LinkedPaths, []layeredfs.QualifiedPath{{Rel: "sub/unreadable.txt"}}) || !slices.Equal(record.UnkeptPaths, []layeredfs.QualifiedPath{{Rel: "pipe"}}) {
		t.Fatalf("linked %+v, unkept %+v", record.LinkedPaths, record.UnkeptPaths)
	}
}

func TestCancelDuringPreparationRetainsThePartialTree(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	testutil.FailErr(t, "partial seed", os.Remove(filepath.Join(task.WorkspaceRoot, "keep.txt")))
	testutil.FailErr(t, "closed dir", os.Mkdir(filepath.Join(task.WorkspaceRoot, "closed"), 0o755))
	writeTreeFile(t, task.WorkspaceRoot, "closed/inner.txt", "inside a closed directory\n")
	testutil.FailErr(t, "close dir", os.Chmod(filepath.Join(task.WorkspaceRoot, "closed"), 0))
	testutil.FailErr(t, "link", os.Symlink("app.txt", filepath.Join(task.WorkspaceRoot, "link")))

	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	record := onlyRecord(t, f.engine, task.ID)
	// Releasing the view opens its directories, so the changes can usually still be named. Either way
	// nothing the closed directory held is lost.
	kept := filepath.Join(record.QuarantineDir, "changed", fixtureRootID)
	if record.UnknownScope {
		kept = filepath.Join(record.QuarantineDir, "tree")
	}
	if raw, err := os.ReadFile(filepath.Join(kept, "closed", "inner.txt")); err != nil || string(raw) != "inside a closed directory\n" {
		t.Fatalf("retained %q err=%v", raw, err)
	}
	if target, err := os.Readlink(filepath.Join(kept, "link")); err != nil || target != "app.txt" {
		t.Fatalf("retained link %q err=%v", target, err)
	}
}

// A canceled caller says nothing about the baseline: the worker stays unresolved for a retry.
func TestAnExpiredCallerDoesNotRetainTheWholeTree(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.engine.Workspace.RetainCanceledWork(ctx, task.ID, task.WorkspaceRoot, task.WorkspaceBaselinePath, projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath})
	assertRetentionBlocked(t, f, task, err)
}

func TestWholeTreeRetentionFailureKeepsTheTree(t *testing.T) {
	f := newEngineFixture(t)
	f.faults = func(_ recovery.TransitionPhase, at string) error {
		if at == "copy_changed_file" || at == "link_changed_file" {
			return syscall.EIO
		}
		return nil
	}
	f.boot()
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	testutil.FailErr(t, "remove pristine tree", os.RemoveAll(enginepaths.PristineTreeForBranchRoot(task.WorkspaceRoot)))

	assertRetentionBlocked(t, f, task, f.engine.Queue.Cancel(t.Context(), task.ID, nil))
}

// A tree with no coordinator to hold its work is never deleted silently.
func TestCancelWithoutARecoveryCoordinatorStaysUnresolved(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	blockPublication(t, task.WorkspaceRoot)
	unrecorded := workspace.NewManager(f.engine.BranchRoot, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	f.engine.Queue.Branches.SetWorkerWorkspaceManager(unrecorded)

	err := f.engine.Queue.Cancel(t.Context(), task.ID, nil)
	assertRetentionBlocked(t, f, task, err)
}

// The canceled folder stays where it is, so the record keeps its own copy of the work: a later write
// into the same file must not change what was interrupted.
func TestCancelRetainsACopyLaterWritesCannotChange(t *testing.T) {
	f := newEngineFixture(t)
	f.faults = func(phase recovery.TransitionPhase, _ string) error {
		if phase == recovery.PhasePublication {
			return errors.New("the checkpoint cannot be published")
		}
		return nil
	}
	f.boot()
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(task.WorkspaceRoot, "app.txt"), 0o751))

	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	record := onlyRecord(t, f.engine, task.ID)
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "written after the cancel\n")
	if got := retainedFile(t, record, "app.txt"); got != "unpromoted edit\n" {
		t.Fatalf("the record changed with the folder: %q", got)
	}
	kept, err := os.Lstat(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "app.txt"))
	testutil.FailErr(t, "stat retained", err)
	if kept.Mode().Perm() != 0o751 {
		t.Fatalf("mode not kept: %v", kept.Mode())
	}
}

// A full disk or an unreadable file cannot stop a cancel while the volume can link. Where it cannot,
// the cancel stays unresolved with the folder intact and a retry finishes it.
func TestCancelLinksOnlyWhatCannotBeCopied(t *testing.T) {
	for name, copyErr := range map[string]error{"disk_full": syscall.ENOSPC, "unreadable": syscall.EACCES} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			linkFails := true
			f.faults = func(phase recovery.TransitionPhase, at string) error {
				switch {
				case phase == recovery.PhasePublication:
					return errors.New("the checkpoint cannot be published")
				case at == "copy_changed_file":
					return copyErr
				case at == "link_changed_file" && linkFails:
					return syscall.EXDEV
				}
				return nil
			}
			f.boot()
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
			before, err := os.Lstat(filepath.Join(task.WorkspaceRoot, "app.txt"))
			testutil.FailErr(t, "stat", err)

			assertRetentionBlocked(t, f, task, f.engine.Queue.Cancel(t.Context(), task.ID, nil))

			linkFails = false
			testutil.FailErr(t, "cancel by link", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
			record := onlyRecord(t, f.engine, task.ID)
			if got := retainedFile(t, record, "app.txt"); got != "unpromoted edit\n" {
				t.Fatalf("retained %q", got)
			}
			kept, err := os.Lstat(filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "app.txt"))
			testutil.FailErr(t, "stat retained", err)
			if !os.SameFile(before, kept) {
				t.Fatal("expected a link where no copy was possible")
			}
		})
	}
}

// [process-crash evidence, not physical power-loss proof] A retention finished by one engine and
// committed by the next keeps one record and the same bytes.
func TestRetentionRetriesAcrossARestartWithoutDuplicating(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	_, err := f.engine.Workspace.RetainCanceledWork(t.Context(), task.ID, task.WorkspaceRoot, task.WorkspaceBaselinePath, projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath})
	testutil.FailErr(t, "retain", err)

	engine := f.boot()
	testutil.FailErr(t, "cancel on the next engine", engine.Queue.Cancel(t.Context(), task.ID, nil))
	if got := retainedFile(t, onlyRecord(t, engine, task.ID), "app.txt"); got != "unpromoted edit\n" {
		t.Fatalf("retained %q", got)
	}
}

func materializedSelector() *adapter.Selector {
	return adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter())
}

func blockPublication(t *testing.T, root string) {
	t.Helper()
	writeTreeFile(t, root, "unreadable.txt", "no read bit\n")
	testutil.FailErr(t, "remove read bit", os.Chmod(filepath.Join(root, "unreadable.txt"), 0))
}

func (f *engineFixture) reconcile() {
	f.t.Helper()
	_, err := f.engine.ReconcileWorkerSandboxes(f.t.Context(), []string{f.project})
	testutil.FailErr(f.t, "reconcile worker folders", err)
}
