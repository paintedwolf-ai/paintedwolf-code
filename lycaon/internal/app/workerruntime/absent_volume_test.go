//go:build darwin || linux

package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round whose drive is away ends, and so does one instructed before the drive is back. The first
// round after that goes on in the same folder with the newest file.
func TestAWorkerGoesOnInItsFolderWhenItsDriveIsBack(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	h := newRoundHost(t, roundKind{lane: true})
	h.project = volume.Dir(t, "project")
	testutil.FailErr(t, "seed the project", os.WriteFile(filepath.Join(h.project, primaryPath.Rel), []byte("trunk\n"), 0o600))
	h.files = workspace.Filesystem{CloneFile: testvolume.CopyAsClone}
	h.restart()
	round := h.start("job-1")
	if enginepaths.WorkerPlacementFolderOf(round.WorkspaceRoot) == "" {
		t.Fatalf("the worker's folder %s is not on the project's drive", round.WorkspaceRoot)
	}
	h.write(round, notesPath, "unfinished\n")

	volume.Eject(t)
	away := h.endWhileAway(round)
	next := h.instruct("job-2")
	h.endWhileAway(next)
	volume.Remount(t)

	again := h.start("job-3")
	if again.WorkspaceRoot != round.WorkspaceRoot {
		t.Fatalf("the worker runs in %s, want %s; the round before ended with %v", again.WorkspaceRoot, round.WorkspaceRoot, away)
	}
	h.requireFile(again, notesPath, "unfinished\n")
}

// endWhileAway runs a turn of a round whose folder cannot be reached and ends the round.
func (h *roundHost) endWhileAway(round *api.WorkerTask) error {
	h.t.Helper()
	_, err := h.turn(round.ID)
	if !errors.Is(err, worker.ErrWorkerBranchUnread) || errors.Is(err, worker.ErrWorkerBranchClaimFailed) {
		h.t.Fatalf("turn of %s without its drive: %v", round.ID, err)
	}
	won, failErr := h.engine.Queue.Fail(h.t.Context(), round, err)
	if failErr != nil || !won {
		h.t.Fatalf("end %s: won=%v err=%v", round.ID, won, failErr)
	}
	return err
}
