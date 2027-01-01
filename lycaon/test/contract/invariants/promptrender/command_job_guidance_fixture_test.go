package promptrender_test

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// verifyJobGuidanceActions compares the delivered blocks with the job
// snapshots and with what the recipient can do with a job.
func verifyJobGuidanceActions(
	hostBlocks []string,
	jobs []bgprocess.JobSnapshot,
	auth hoststate.TurnAuthority,
) error {
	running := slices.ContainsFunc(jobs, func(j bgprocess.JobSnapshot) bool { return !j.Exited })
	joined := strings.Join(hostBlocks, "\n")
	for _, j := range jobs {
		if !strings.Contains(joined, "handle="+j.Handle) {
			return fmt.Errorf("job handle %s not delivered", j.Handle)
		}
	}
	for _, action := range []struct {
		call    string
		offered bool
	}{
		{"`kill <handle>`", running && auth.Reader.Facts()["token_session_owned_process_control"] == true},
		{"FROM output WHERE task_id", len(jobs) > 0 && auth.Reader.CanQueryTable("output")},
	} {
		if got := strings.Contains(ledgerBlocks(hostBlocks), action.call); got != action.offered {
			return fmt.Errorf("%s delivered=%t, recipient can=%t", action.call, got, action.offered)
		}
	}
	return nil
}

// ledgerBlocks keeps the blocks that list jobs.
func ledgerBlocks(blocks []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(blocks), func(block string) bool {
		return !strings.Contains(block, "## Live handles")
	}), "\n")
}

type jobOccKind string

const (
	occRunning    jobOccKind = "running"
	occExitedOnly jobOccKind = "exited_only"
	occNoJob      jobOccKind = "no_job"
)

// jobClock is the fixed render time for job blocks the test renders directly.
var jobClock = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
