//go:build unix

package exec

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// EndRecorded ends the programs of a command by the record of its first process,
// which is all that a later engine has. A supervisor is asked to end them and is
// waited for; without one its session is ended. It returns nil only when nothing
// of the command is known to be left, and otherwise ErrStopIncomplete.
func EndRecorded(first osprocess.Incarnation) error {
	return defaultReaperOps().endRecorded(first)
}

func (ops reaperOps) endRecorded(first osprocess.Incarnation) error {
	var look func() error
	supervised, err := ops.supervises(first)
	switch {
	case err != nil:
		return stopIncomplete(fmt.Errorf("read what process %d runs: %w", first.PID, err))
	case supervised:
		look = ops.askSupervisor(first, true)
	default:
		end := ops.newSessionEnd(first, false, []osprocess.Incarnation{first})
		_ = end.run() // lookAgain has the last word
		look = end.lookAgain
	}
	return stopIncomplete(awaitEnd([]func() error{look}, ops.drainLimit))
}

// RecordedMayRun reports that nothing proves the end of the command whose first
// process is recorded: that process or a member of its session may still run.
func RecordedMayRun(first osprocess.Incarnation) bool {
	return platformOps().newSessionEnd(first, false, []osprocess.Incarnation{first}).lookAgain() != nil
}
