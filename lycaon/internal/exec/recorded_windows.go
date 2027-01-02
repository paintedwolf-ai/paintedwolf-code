//go:build windows

package exec

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// EndRecorded has nothing to end: the kernel ends a job with the engine that held
// it. A process that is still there is reported.
func EndRecorded(first osprocess.Incarnation) error {
	if !RecordedMayRun(first) {
		return nil
	}
	return stopIncomplete(fmt.Errorf("process %d may still run", first.PID))
}

// RecordedMayRun reports that nothing proves the end of the recorded process.
func RecordedMayRun(first osprocess.Incarnation) bool { return !first.Ended() }
