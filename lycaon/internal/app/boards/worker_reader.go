package boards

import "github.com/lycaon/lycaon/internal/workerops"

// WorkerReader reads this runtime's workers.
func (r *Runtime) WorkerReader() workerops.Reader {
	var landings workerops.Landings
	if r.deps.Workers.Queue != nil {
		landings = r.deps.Workers.Queue.Branches
	}
	return workerops.NewReader(r.WorkerRecords, r.deps.Workers.Tasks, r.deps.Sessions.Decisions, landings, r.deps.Sessions.Checkpoints)
}
