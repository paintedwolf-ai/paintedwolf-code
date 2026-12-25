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
// round after that goes on in the same folder with the newest file. An engine that serves a mounted
// folder keeps its drive from being ejected, so there the drive goes while the engine is stopped.
func TestAWorkerGoesOnInItsFolderWhenItsDriveIsBack(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for name, kind := range roundKinds {
		if !kind.lane {
			continue
		}
		t.Run(name, func(t *testing.T) {
			h := newRoundHost(t, kind)
			h.project = volume.Dir(t, name)
			testutil.FailErr(t, "seed the project", os.WriteFile(filepath.Join(h.project, primaryPath.Rel), []byte("trunk\n"), 0o600))
			h.files = workspace.Filesystem{CloneFile: testvolume.CopyAsClone}
			h.restart()
			round := h.start("job-1")
			if enginepaths.WorkerPlacementFolderOf(round.WorkspaceRoot) == "" {
				t.Fatalf("the worker's folder %s is not on the project's drive", round.WorkspaceRoot)
			}
			h.write(round, notesPath, "unfinished\n")

			if kind.mounted {
				h.stop(round)
				h.closeFiles(round)
			}
			volume.Eject(t)
			if kind.mounted {
				h.startAgain()
				if after, ok := h.engine.Queue.Get(round.ID); !ok || after.Status != api.WorkerStatusRunning {
					t.Fatalf("after a restart without its drive the round is %+v", after)
				}
			}
			away := h.endWhileAway(round)
			h.endWhileAway(h.instruct("job-2"))
			volume.Remount(t)

			again := h.start("job-3")
			if again.WorkspaceRoot != round.WorkspaceRoot {
				t.Fatalf("the worker runs in %s, want %s; the round before ended with %v", again.WorkspaceRoot, round.WorkspaceRoot, away)
			}
			h.requireFile(again, notesPath, "unfinished\n")
			if kind.mounted {
				h.closeFiles(again)
			}
		})
	}
}

// closeFiles closes what a mounted view holds open on its drive, as the end of its engine does.
func (h *roundHost) closeFiles(task *api.WorkerTask) {
	h.t.Helper()
	if !h.liveView(task.WorkspaceRoot).Core.ParkBacking() {
		h.t.Fatalf("the files of %s are still in use", task.ID)
	}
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
