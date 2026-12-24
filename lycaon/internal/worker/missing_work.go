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

// MissingWork names the unsaved changes that an interruption left out of a round's workspace, or nil
// when nothing was. That can be an interruption of the round itself, or the one that lost the
// workspace the round's own replaced. Facts that cannot be read are stated as unread, so one damaged
// record does not hold up the requests that carry them.
func (b *BranchService) MissingWork(ctx context.Context, jobID string) (*api.WorkerMissingWork, error) {
	b.mu.Lock()
	reader, readable := b.workerWorkspace.(InterruptedWorkReader)
	lanes := b.lanes
	b.mu.Unlock()
	if !readable {
		return nil, nil
	}
	out := &api.WorkerMissingWork{}
	for root := ""; jobID != ""; {
		task, _, err := b.store.readTask(ctx, jobID)
		var damaged *jobstate.DamagedError
		if errors.As(err, &damaged) {
			return &api.WorkerMissingWork{Unread: true}, nil
		}
		if err != nil {
			return nil, err
		}
		if task == nil {
			break
		}
		if root == "" {
			root = strings.TrimSpace(task.WorkspaceRoot)
		}
		if root != "" {
			records, err := reader.InterruptedWork(root)
			if err != nil {
				workerWorkspaceLog.Warn("read interrupted work", "job_id", jobID, "err", err)
				return &api.WorkerMissingWork{Unread: true}, nil
			}
			b.addMissingWork(ctx, out, task, records)
		}
		if lanes == nil || lanes.Records == nil {
			break
		}
		if jobID, root, _, err = lanes.Records.RoundOfLostLane(ctx, jobID); err != nil {
			return nil, err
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

// addMissingWork adds what the round's own interruptions set aside.
func (b *BranchService) addMissingWork(ctx context.Context, out *api.WorkerMissingWork, task *api.WorkerTask, records []recovery.InterruptedWorkingRecord) {
	records = slices.DeleteFunc(records, func(record recovery.InterruptedWorkingRecord) bool { return !fromRound(task, record) })
	if len(records) == 0 {
		return
	}
	prefixes := map[string]string{}
	for _, root := range b.rootRefs(ctx, task) {
		if !root.IsPrimary {
			prefixes[root.ID] = "@" + root.Label + "/"
		}
	}
	for _, record := range records {
		out.PathsUnknown = out.PathsUnknown || record.UnknownScope
		if record.QuarantineDir != "" {
			out.Folders = append(out.Folders, record.QuarantineDir)
		}
		for _, affected := range record.AffectedPaths {
			out.Paths = append(out.Paths, prefixes[affected.RootID]+affected.Rel)
		}
	}
}

// fromRound reports whether a record was set aside from the round's own work. A lane outlives its
// rounds, and a stop sets work aside after it ends the round.
func fromRound(task *api.WorkerTask, record recovery.InterruptedWorkingRecord) bool {
	if record.CreatedAt.Before(task.CreatedAt) {
		return false
	}
	return task.Status == api.WorkerStatusCanceled || task.CompletedAt == nil || !record.CreatedAt.After(*task.CompletedAt)
}
