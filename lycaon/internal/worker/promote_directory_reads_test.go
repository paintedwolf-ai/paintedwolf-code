package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDropRequiresReadableDirectorySelection(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	dir := filepath.Join(task.WorkspaceRoot, "out")
	completed := f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "create output", os.Mkdir(dir, 0o755))
		testutil.FailErr(t, "write output", os.WriteFile(filepath.Join(dir, "child"), []byte("first"), 0o644))
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	})
	svc := newMergeServiceForFixture(t, f)
	ctx := t.Context()
	_, err := svc.PreviewForSession(ctx, "", completed.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	work, err := svc.resolvePromoteWork(ctx, "", completed.ID)
	testutil.FailErr(t, "resolve published result", err)
	defer work.lease.Release()
	if work.checkpointID == "" {
		t.Fatal("missing published result")
	}
	testutil.FailErr(t, "move later output", os.Rename(dir, filepath.Join(task.WorkspaceRoot, "later")))
	in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: "out/child", Action: api.WorkerPromoteResolutionActionDrop}}}
	failure := errors.New("round unavailable")
	reads := 0
	session.SetRoundCheckpoints(func(_ context.Context, id string) (workerrecords.Round, bool, error) {
		reads++
		if reads == 2 {
			return workerrecords.Round{}, false, failure
		}
		return workerrecords.Round{JobID: id, CheckpointID: work.checkpointID, SettledAt: "2026-01-01T00:00:00Z"}, true, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	_, paths, _, err := svc.preparePromoteOverlayPlans(ctx, work, in)
	if !errors.Is(err, failure) || len(paths) != 0 {
		t.Fatalf("failed directory read after preview: reads=%d paths=%v err=%v", reads, paths, err)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "later", "child"), "first")
}

func TestDropRefusesUnreadableLiveParent(t *testing.T) {
	for _, side := range []string{"branch", "project"} {
		t.Run(side, func(t *testing.T) {
			branch, project := t.TempDir(), t.TempDir()
			root := branch
			if side == "project" {
				root = project
			}
			testutil.FailErr(t, "make parent unreadable", os.Symlink("loop", filepath.Join(root, "loop")))
			task := &api.WorkerTask{WorkspaceRoot: branch, WorkspacePath: project, WorkspaceOverlayPath: filepath.Join(branch, "overlay")}
			const child = "loop/child"
			work := promoteWork{task: task, paths: []string{child}}
			in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: child, Action: api.WorkerPromoteResolutionActionDrop}}}
			_, paths, _, err := new(MergeService).preparePromoteOverlayPlans(t.Context(), work, in)
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != filepath.Join(root, child) || len(paths) != 0 {
				t.Fatalf("unreadable %s parent: paths=%v err=%v", side, paths, err)
			}
		})
	}
}
