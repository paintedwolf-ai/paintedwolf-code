package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type withdrawRecord struct {
	path string
	done bool
	err  error
}

// Capture runs after the merge claim and preview validation, before applying any files.
func (w *withdrawRecord) RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation) {
	w.err = os.Rename(w.path, w.path+".held")
	w.done = true
}

func TestLandingRequiresTheChosenCheckpoint(t *testing.T) {
	t.Run("single", func(t *testing.T) { checkInterruptedLanding(t, false) })
	t.Run("stacked", func(t *testing.T) { checkInterruptedLanding(t, true) })
}

func checkInterruptedLanding(t *testing.T, stacked bool) {
	ctx := t.Context()
	selector := fixtureMountedSelector()
	f := newLayeredWorkerFixture(t, selector)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))
	parent := f.claim(t)
	task := f.completeWithChange(t, parent, func() {
		writeThroughClaimedView(t, selector, parent, "main.go", "package parent\n")
	})
	if stacked {
		child := f.claimChild(t, parent.ID)
		task = f.completeWithChange(t, child, func() {
			writeThroughClaimedView(t, selector, child, "child.go", "package child\n")
		})
	}
	_, manifest, ok, err := session.OpenTaskCheckpointStore(ctx, task, "")
	testutil.FailErr(t, "open chosen checkpoint", err)
	if !ok || manifest.CheckpointID == "" || (len(manifest.ParentCheckpoints) > 0) != stacked {
		t.Fatalf("wrong choice: checkpoint %q with parents %v", manifest.CheckpointID, manifest.ParentCheckpoints)
	}
	capture := &withdrawRecord{path: filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), enginepaths.WorkerRecord.Name())}
	svc := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, DataDir: t.TempDir(), Workspace: f.manager, Captures: capture}
	result, err := svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "withdraw the selected record", capture.err)
	if !capture.done || !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) || result.Status == api.WorkerMergeStatusMerged {
		t.Fatalf("withdrawn=%v, merge status=%s, failure=%v", capture.done, result.Status, err)
	}
	tx, err := beginPromoteTransaction(t.TempDir(), task.ID, nil)
	testutil.FailErr(t, "begin separate application", err)
	if err := session.ApplyTaskCheckpoint(ctx, tx.txn, task, svc.taskRootRefs(ctx, task), manifest.CheckpointID, nil); !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
		t.Fatalf("applying a missing selection returned %v", err)
	}
	testutil.FailErr(t, "close separate application", tx.txn.Rollback(ctx))
	if got, ok := f.queue.reads.Get(task.ID); !ok || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("withdrawn record left job %+v", got)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	if _, err := os.Lstat(filepath.Join(f.source, "child.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child path after failed landing: %v", err)
	}
	testutil.FailErr(t, "restore record", os.Rename(capture.path+".held", capture.path))
	svc.Captures = nil
	result, err = svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land the restored checkpoint", err)
	if got, ok := f.queue.reads.Get(task.ID); !ok || got.MergeStatus != api.WorkerMergeStatusMerged || result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("restored record left job %+v, result %s", got, result.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package parent\n")
	if stacked {
		assertFileHolds(t, filepath.Join(f.source, "child.go"), "package child\n")
	}
}
