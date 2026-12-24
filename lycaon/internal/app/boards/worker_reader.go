package boards

import "github.com/lycaon/lycaon/internal/workerops"

// WorkerReader reads this runtime's workers.
func (r *Runtime) WorkerReader() workerops.Reader {
	var landings workerops.Landings
	if queue := r.deps.Workers.Queue; queue != nil && queue.Branches != nil {
		landings = queue.Branches
	}
	return workerops.NewReader(r.WorkerRecords, r.deps.Workers.Tasks, r.deps.Sessions.Decisions, landings, r.deps.Sessions.Checkpoints)
}
