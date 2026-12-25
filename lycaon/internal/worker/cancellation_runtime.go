package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SpaceReserveReleaser frees room set aside for finishing a cancel on a full volume.
type SpaceReserveReleaser interface {
	ReleaseSpaceReserve() bool
}

var _ SpaceReserveReleaser = (*workspace.Manager)(nil)

// StoppedBranchReleaser proves that a stopped worker's view and programs are gone before the stop
// commits. A branch that stays can publish again in its next round.
type StoppedBranchReleaser interface {
	ReleaseStoppedBranch(ctx context.Context, jobID, root string, stays bool) error
}

var _ StoppedBranchReleaser = (*workspace.Manager)(nil)

// retryOnFullDisk gives a cancellation write one more try with the reserve freed. A worker that
// filled the volume the database shares must still be cancelable, or nothing can free the space.
func (b *BranchService) retryOnFullDisk(write func() error) error {
	err := write()
	if !db.IsDiskFull(err) {
		return err
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if releaser, ok := ws.(SpaceReserveReleaser); ok && releaser.ReleaseSpaceReserve() {
		return write()
	}
	return err
}

// releaseStoppedRuntime runs on every cancellation path because each one finishes here. On failure the
// job stays cancel-requested and maintenance retries it. Files are never such a failure: they stay
// where they are, and the round ends.
func (b *BranchService) releaseStoppedRuntime(ctx context.Context, jobID string) error {
	task, _, err := b.store.readTask(ctx, jobID)
	if task, err = jobstate.Readable(task, err); err != nil {
		return fmt.Errorf("read worker %s to release its workspace: %w", jobID, err)
	}
	if task == nil || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		return err
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if releaser, ok := ws.(StoppedBranchReleaser); ok {
		return releaser.ReleaseStoppedBranch(ctx, jobID, task.WorkspaceRoot, held)
	}
	return workspace.RefuseMountedBranch(task.WorkspaceRoot)
}
