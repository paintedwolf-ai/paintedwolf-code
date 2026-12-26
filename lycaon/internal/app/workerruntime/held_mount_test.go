package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// Storage that came back under a mount the system will not release ends the round with its files
// kept. After a restart the worker goes on with the newest one.
func TestAWorkerGoesOnAfterARestartWhenItsOldMountStays(t *testing.T) {
	h := newRoundHost(t, roundKind{lane: true, mounted: true})
	h.unmount = func(context.Context, string, string) error { return errors.New("mount is busy") }
	h.restart()
	round := h.start("job-1")
	h.write(round, notesPath, "unfinished\n")
	h.replaceStorage(round)

	_, err := h.turn(round.ID)
	if !errors.Is(err, worker.ErrWorkerBranchUnread) || !errors.Is(err, recovery.ErrUnresolvedSettlement) {
		t.Fatalf("turn over a mount that stays: %v", err)
	}
	won, failErr := h.engine.Queue.Fail(t.Context(), round, err)
	if failErr != nil || !won {
		t.Fatalf("end the round: won=%v err=%v", won, failErr)
	}

	h.stop(round)
	h.unmount = nil
	h.startAgain()

	next := h.start("job-2")
	if next.WorkspaceRoot != round.WorkspaceRoot {
		t.Fatalf("the worker runs in %s, want %s", next.WorkspaceRoot, round.WorkspaceRoot)
	}
	h.requireFile(next, notesPath, "unfinished\n")
}

// replaceStorage puts the files of a mounted view in a new folder at the same place, as a drive
// that was pulled out and came back does.
func (h *roundHost) replaceStorage(task *api.WorkerTask) {
	h.t.Helper()
	at := filepath.Join(h.liveView(task.WorkspaceRoot).BackingDir, "working")
	info, err := os.Stat(at)
	testutil.FailErr(h.t, "read the view's storage", err)
	testutil.FailErr(h.t, "take the storage away", os.Rename(at, at+".old"))
	testutil.FailErr(h.t, "put new storage there", os.Mkdir(at, info.Mode().Perm()))
	files, err := os.ReadDir(at + ".old")
	testutil.FailErr(h.t, "list the storage", err)
	for _, file := range files {
		testutil.FailErr(h.t, "bring back "+file.Name(), os.Rename(filepath.Join(at+".old", file.Name()), filepath.Join(at, file.Name())))
	}
	testutil.FailErr(h.t, "drop the empty folder", os.Remove(at+".old"))
}
