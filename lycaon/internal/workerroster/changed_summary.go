package workerroster

import (
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// resultChangedSummary returns the stored changed-path summary for job, falling
// back to summarizing the job's recorded changed paths when no stored summary exists.
func (s Source) resultChangedSummary(job *api.WorkerTask) workercompletion.ChangedPathSummary {
	if job == nil {
		return workercompletion.ChangedPathSummary{}
	}
	if s.ChangedSummary != nil {
		if stored, ok := s.ChangedSummary(job.ID); ok && stored != nil && !stored.Empty() {
			return *stored.Clone()
		}
	}
	if job.Result == nil || job.Result.ChangeReport == nil || len(job.Result.ChangeReport.ChangedPaths) == 0 {
		return workercompletion.ChangedPathSummary{}
	}
	var suggested []string
	if paths := job.EffectiveScope().Paths; len(paths) > 0 {
		suggested = paths
	} else {
		suggested = job.Files
	}
	return workercompletion.SummarizeChangedEntries(
		workercompletion.ChangedEntriesFromPaths(job.Result.ChangeReport.ChangedPaths),
		suggested,
	)
}
