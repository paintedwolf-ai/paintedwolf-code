package worker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxMissingPaths bounds the paths one worker's facts name.
const maxMissingPaths = 12

// InterruptedWorkReader lists the unsaved changes set aside from a branch's lost views.
type InterruptedWorkReader interface {
	InterruptedWork(root string) ([]recovery.InterruptedWorkingRecord, error)
}

var _ InterruptedWorkReader = (*workspace.Manager)(nil)

// MissingWork names the unsaved changes that an interruption of a round set aside, or nil when
// nothing was. Facts that cannot be read are stated as unread, so one damaged record does not hold
// up the requests that carry them.
func (b *BranchService) MissingWork(ctx context.Context, jobID string) (*api.WorkerMissingWork, error) {
	task, _, err := b.store.readTask(ctx, jobID)
	var damaged *jobstate.DamagedError
	if errors.As(err, &damaged) {
		return &api.WorkerMissingWork{Unread: true}, nil
	}
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	reader, ok := b.workerWorkspace.(InterruptedWorkReader)
	b.mu.Unlock()
	if !ok || task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil, nil
	}
	records, err := reader.InterruptedWork(task.WorkspaceRoot)
	if err != nil {
		workerWorkspaceLog.Warn("read interrupted work", "job_id", jobID, "err", err)
		return &api.WorkerMissingWork{Unread: true}, nil
	}
	records = slices.DeleteFunc(records, func(record recovery.InterruptedWorkingRecord) bool { return !fromRound(task, record) })
	prefixes := map[string]string{}
	for _, root := range b.rootRefs(ctx, task) {
		if !root.IsPrimary {
			prefixes[root.ID] = "@" + root.Label + "/"
		}
	}
	out := &api.WorkerMissingWork{}
	for _, record := range records {
		out.PathsUnknown = out.PathsUnknown || record.UnknownScope
		if record.QuarantineDir != "" {
			out.Folders = append(out.Folders, record.QuarantineDir)
		}
		for _, affected := range record.AffectedPaths {
			out.Paths = append(out.Paths, prefixes[affected.RootID]+affected.Rel)
		}
	}
	if len(out.Paths) == 0 && !out.PathsUnknown {
		return nil, nil
	}
	slices.Sort(out.Paths)
	out.Paths = slices.Compact(out.Paths)
	if len(out.Paths) > maxMissingPaths {
		out.PathsOmitted = len(out.Paths) - maxMissingPaths
		out.Paths = out.Paths[:maxMissingPaths]
	}
	return out, nil
}

// fromRound reports whether a record was set aside from the round's own work. A lane outlives its
// rounds, and a stop sets work aside after it ends the round.
func fromRound(task *api.WorkerTask, record recovery.InterruptedWorkingRecord) bool {
	if record.CreatedAt.Before(task.CreatedAt) {
		return false
	}
	return task.Status == api.WorkerStatusCanceled || task.CompletedAt == nil || !record.CreatedAt.After(*task.CompletedAt)
}
