package promptrender_test

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/toolreach"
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

// recallViewCallable derives whether view is independently callable on auth
// from offered tools, effective profile grants/denies and root reach in
// auth.Reach, and the projected recall schema (never from Reader.Facts).
func recallViewCallable(auth hoststate.TurnAuthority, view string) bool {
	if !slices.Contains(auth.Offered, "recall") || !auth.Reach.RecallViewAllowed(view) {
		return false
	}
	if _, hasSchema := auth.Schemas["recall"]; hasSchema {
		if !auth.Reach.AcceptsField("recall", "record.view") || !auth.Reach.AcceptsStringValue("recall", "record.view", view) {
			return false
		}
	}
	return true
}

func classifyOutputReaderRoute(auth hoststate.TurnAuthority) outputReaderRoute {
	if recallViewCallable(auth, "job.output") {
		return routeCallable
	}
	if auth.Reach.Status("recall") == toolreach.Loadable && auth.Reach.RecallViewAllowed("job.output") && slices.Contains(auth.Offered, "request_tools") {
		return routeLoadable
	}
	return routeUnavailable
}

func parsedRecallViewCalls(cat *toolvocab.Catalog, hostBlocks []string, view string) []toolvocabtest.CallExample {
	var matched []toolvocabtest.CallExample
	for _, ex := range parsedCallsForTool(cat, hostBlocks, "recall") {
		rec, ok := ex.Args["record"].(map[string]any)
		if !ok {
			continue
		}
		if v, ok := rec["view"].(string); ok && v == view {
			matched = append(matched, ex)
		}
	}
	return matched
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
	directCalls := parsedRecallViewCalls(cat, hostBlocks, "job.output")
	hasOutputLoader := slices.ContainsFunc(parsedCallsForTool(cat, hostBlocks, "request_tools"), func(ex toolvocabtest.CallExample) bool {
		need := fmt.Sprint(ex.Args["need"])
		return need == "command_output" || need == "recall" || need == "job.output"
	})
	hasWaitProcessDone := slices.ContainsFunc(parsedCallsForTool(cat, hostBlocks, "wait"), func(ex toolvocabtest.CallExample) bool {
		return strings.Contains(ex.Raw, "process_done")
	})

	if len(jobs) == 0 {
		if len(directCalls) > 0 || hasOutputLoader || hasWaitProcessDone {
			return fmt.Errorf("no job, yet job actions delivered (direct=%d, loader=%t, wait=%t)", len(directCalls), hasOutputLoader, hasWaitProcessDone)
		}
		return nil
	}
	for _, j := range jobs {
		if !strings.Contains(joined, j.Handle) {
			return fmt.Errorf("job handle %s not delivered", j.Handle)
		}
	}
	if hasOutputLoader {
		return fmt.Errorf("job ledger emitted unexpected output loader request_tools call (route=%s)", route)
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
