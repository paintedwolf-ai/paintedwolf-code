package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

// Several rounds may name the same folder. An unbound job has no recorded
// view yet, even when its eventual folder would be named after the job.
func (b *BranchService) recordedBranchJobs(ctx context.Context) (map[enginepaths.BranchName][]db.ListWorkerJobsForBranchRetentionRow, error) {
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return nil, err
	}
	owners := make(map[enginepaths.BranchName][]db.ListWorkerJobsForBranchRetentionRow)
	for _, row := range rows {
		if name := enginepaths.BranchNameOf(db.StringFromNull(row.WorkspaceRelpath)); name != "" {
			owners[name] = append(owners[name], row)
		}
	}
	return owners, nil
}
