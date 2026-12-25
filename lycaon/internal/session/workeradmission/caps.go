package workeradmission

import "github.com/lycaon/lycaon/internal/spawn"

func CoordinatorTaskConcurrencyCap(maxWorkers int) int {
	if maxWorkers > 0 {
		return maxWorkers
	}
	return spawn.MaxInFlightTaskWorkers
}
