package workerroster

import "github.com/lycaon/lycaon/pkg/api"

// resultChangedSummary returns the stored changed-path summary for job.
func (s Source) resultChangedSummary(job *api.WorkerTask) api.ChangedPathSummary {
	if job == nil {
		return api.ChangedPathSummary{}
	}
	if s.ChangedSummary != nil {
		if stored, ok := s.ChangedSummary(job.ID); ok && stored != nil && !stored.Empty() {
			return *stored.Clone()
		}
	}
	if job.Result != nil && job.Result.ChangeReport != nil &&
		job.Result.ChangeReport.Changed != nil && !job.Result.ChangeReport.Changed.Empty() {
		return *job.Result.ChangeReport.Changed.Clone()
	}
	return api.ChangedPathSummary{}
}
