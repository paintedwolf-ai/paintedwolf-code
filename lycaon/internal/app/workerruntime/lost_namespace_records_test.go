package workerruntime

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A view's working log records every namespace change as it happens, so settling a view that was
// never released reports exactly the paths it changed. Only a view whose log is gone reports its
// changes since the last barrier as unknown.
func TestSettlingAnUnreleasedViewReportsTheScopeItsWorkingLogNames(t *testing.T) {
	keep := layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "keep.txt"}
	t.Run("a_deletion_after_the_checkpoint", func(t *testing.T) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		testutil.FailErr(t, "delete after the barrier", view.Core.Unlink(keep, false))

		coord := f.boot().Recovery
		report := coord.RecoverWorkerRuntime(t.Context(), task.ID)
		before, err := coord.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read interruption", err)
		again := f.boot().Recovery
		repeated := again.RecoverWorkerRuntime(t.Context(), task.ID)
		after, err := again.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read after another restart", err)
		if repeated.Interrupted == nil || len(before.Transitions) != len(after.Transitions) {
			t.Fatalf("same interruption recorded again: %d -> %d, %+v", len(before.Transitions), len(after.Transitions), repeated)
		}
		if !report.Deletable() || report.Interrupted == nil || report.Interrupted.UnknownScope || !slices.Contains(report.Interrupted.AffectedPaths, keep) {
			t.Fatalf("the logged deletion must be reported: %+v", report)
		}
		if quarantineHolds(t, report.Interrupted.QuarantineDir, "checkpoint-A\n") {
			t.Fatal("bytes already in the checkpoint are not copied again")
		}
	})
	t.Run("an_edit_after_the_checkpoint", func(t *testing.T) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		mutate(t, view, "unsealed-after-A\n")

		coord := f.boot().Recovery
		report := coord.RecoverWorkerRuntime(t.Context(), task.ID)
		before, err := coord.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read interruption", err)
		again := f.boot().Recovery
		repeated := again.RecoverWorkerRuntime(t.Context(), task.ID)
		after, err := again.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read after another restart", err)
		if repeated.Interrupted == nil || len(before.Transitions) != len(after.Transitions) {
			t.Fatalf("same interruption recorded again: %d -> %d, %+v", len(before.Transitions), len(after.Transitions), repeated)
		}
		if !report.Deletable() || report.Interrupted == nil || report.Interrupted.UnknownScope || !slices.Contains(report.Interrupted.AffectedPaths, primaryPath) {
			t.Fatalf("report %+v", report)
		}
		if !quarantineHolds(t, report.Interrupted.QuarantineDir, "unsealed-after-A\n") {
			t.Fatal("bytes on disk are preserved")
		}
	})
	t.Run("a_lost_log_leaves_the_scope_unknown", func(t *testing.T) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		testutil.FailErr(t, "delete after the barrier", view.Core.Unlink(keep, false))
		testutil.FailErr(t, "lose the log", os.Remove(filepath.Join(view.BackingDir, "journal", "working.log")))

		coord := f.boot().Recovery
		report := coord.RecoverWorkerRuntime(t.Context(), task.ID)
		before, err := coord.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read interruption", err)
		again := f.boot().Recovery
		repeated := again.RecoverWorkerRuntime(t.Context(), task.ID)
		after, err := again.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "read after another restart", err)
		if repeated.Interrupted == nil || len(before.Transitions) != len(after.Transitions) {
			t.Fatalf("same interruption recorded again: %d -> %d, %+v", len(before.Transitions), len(after.Transitions), repeated)
		}
		if !report.Deletable() || report.Interrupted == nil || !report.Interrupted.UnknownScope {
			t.Fatalf("lost records must be reported: %+v", report)
		}
		if report.Interrupted.InterruptedPhase != recovery.PhaseActiveMutation || len(report.Interrupted.AffectedPaths) != 0 {
			t.Fatalf("record %+v", report.Interrupted)
		}
	})
	t.Run("a_released_view_reports_no_interruption", func(t *testing.T) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
		records, err := f.engine.Recovery.ListInterruptedRecords(task.ID)
		testutil.FailErr(t, "interrupted records", err)
		// The stopped round's own result holds the checkpoint until somebody decides on it.
		got, _ := f.engine.Tasks.Get(task.ID)
		if len(records) != 0 || got.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("the round is %+v, records %+v", got, records)
		}
	})
}
