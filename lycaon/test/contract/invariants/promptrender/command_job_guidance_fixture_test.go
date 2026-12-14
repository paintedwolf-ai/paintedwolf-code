package promptrender_test

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type outputReaderRoute string

const (
	routeCallable    outputReaderRoute = "callable"
	routeLoadable    outputReaderRoute = "loadable"
	routeUnavailable outputReaderRoute = "unavailable"
)

func classifyOutputReaderRoute(auth hoststate.TurnAuthority) outputReaderRoute {
	if allowed, _ := auth.Reader.Facts()["profile_has_recall_job_output"].(bool); allowed {
		return routeCallable
	}
	if slices.Contains(auth.Reader.Requestable(), "recall") && slices.Contains(auth.Offered, "request_tools") {
		return routeLoadable
	}
	return routeUnavailable
}

// verifyJobGuidanceActions derives the expected job actions from the job
// snapshots and the recipient's offered, requestable and projected schemas, and
// compares them with the calls parsed from the delivered host blocks.
func verifyJobGuidanceActions(
	cat *toolvocab.Catalog,
	hostBlocks []string,
	jobs []bgprocess.JobSnapshot,
	auth hoststate.TurnAuthority,
) error {
	hasRunning := false
	for _, j := range jobs {
		if !j.Exited {
			hasRunning = true
		}
	}
	route := classifyOutputReaderRoute(auth)
	waitAdmitted := slices.Contains(auth.Offered, "wait") && inject.WaitSchemaAllowsProcessDone(auth.Schemas["wait"])

	joined := strings.Join(hostBlocks, "\n")
	directCalls := slices.DeleteFunc(parsedCallsForTool(cat, hostBlocks, "recall"), func(ex toolvocabtest.CallExample) bool {
		return !strings.Contains(ex.Raw, `"job.output"`)
	})
	hasWaitProcessDone := slices.ContainsFunc(parsedCallsForTool(cat, hostBlocks, "wait"), func(ex toolvocabtest.CallExample) bool {
		return strings.Contains(ex.Raw, "process_done")
	})

	if len(jobs) == 0 {
		if len(directCalls) > 0 || hasWaitProcessDone {
			return fmt.Errorf("no job, yet job actions delivered (direct=%d, wait=%t)", len(directCalls), hasWaitProcessDone)
		}
		return nil
	}
	for _, j := range jobs {
		if !strings.Contains(joined, j.Handle) {
			return fmt.Errorf("job handle %s not delivered", j.Handle)
		}
	}
	if hasRunning {
		if (len(directCalls) > 0) != (route == routeCallable) {
			return fmt.Errorf("running job recall(job.output) call=%t, route=%s", len(directCalls) > 0, route)
		}
		if hasWaitProcessDone != waitAdmitted {
			return fmt.Errorf("running job wait(process_done)=%t, wait admitted=%t", hasWaitProcessDone, waitAdmitted)
		}
		return nil
	}
	if hasWaitProcessDone {
		return fmt.Errorf("exited job delivered wait(process_done)")
	}
	if (len(directCalls) > 0) != (route == routeCallable) {
		return fmt.Errorf("exited job recall(job.output) call=%t, route=%s", len(directCalls) > 0, route)
	}
	return nil
}

type jobOccKind string

const (
	occRunning    jobOccKind = "running"
	occExitedOnly jobOccKind = "exited_only"
	occNoJob      jobOccKind = "no_job"
)

// jobClock is the fixed render time for job blocks the test renders directly.
var jobClock = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
