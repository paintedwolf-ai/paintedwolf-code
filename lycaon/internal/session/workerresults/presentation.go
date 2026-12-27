package workerresults

import "github.com/lycaon/lycaon/pkg/api"

// PublicReport keeps the source identity used to assess receipts inside the host.
func PublicReport(report api.WorkerChangeReport) api.WorkerChangeReport {
	report.SourceRevision, report.SourceRootDigest = "", ""
	report.SettledCheckIds = nil
	return report
}

func PublicResult(result *api.WorkerResult) *api.WorkerResult {
	if result == nil || result.ChangeReport == nil {
		return result
	}
	out := *result
	report := PublicReport(*result.ChangeReport)
	out.ChangeReport = &report
	return &out
}

// PublicTasks detaches the presentation from the jobs used for settlement.
func PublicTasks(tasks []api.WorkerTask) []api.WorkerTask {
	out := make([]api.WorkerTask, len(tasks))
	for i, task := range tasks {
		task.Result = PublicResult(task.Result)
		out[i] = task
	}
	return out
}
