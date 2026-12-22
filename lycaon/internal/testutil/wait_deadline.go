package testutil

import (
	"math"
	"os"
	"strconv"
	"testing"
	"time"
)

// reportLeadEnv carries the seconds before the Go timeout at which the runner's
// exec program asks a test binary for its pending waits.
const reportLeadEnv = "PW_TEST_REPORT_SECONDS"

// WaitDeadline returns when a wait bounded by the test's deadline gives up, so
// its own report lands before Go's timeout panic: the test deadline less the
// runner's report lead. ok is false when the test has no deadline.
func WaitDeadline(t testing.TB) (time.Time, bool) {
	t.Helper()
	timed, ok := t.(interface{ Deadline() (time.Time, bool) })
	if !ok {
		return time.Time{}, false
	}
	deadline, ok := timed.Deadline()
	if !ok {
		return time.Time{}, false
	}
	lead := os.Getenv(reportLeadEnv)
	if lead == "" {
		return deadline, true
	}
	seconds, err := strconv.ParseFloat(lead, 64)
	nanos := seconds * float64(time.Second)
	if err != nil || nanos < 0 || math.IsNaN(nanos) || nanos >= 1<<63 {
		t.Fatalf("%s=%q is not a lead in seconds", reportLeadEnv, lead)
		return time.Time{}, false
	}
	return deadline.Add(-time.Duration(nanos)), true
}

// WaitTimeout adapts the runner's wait deadline for APIs where zero selects the default.
func WaitTimeout(t testing.TB) time.Duration {
	t.Helper()
	deadline, ok := WaitDeadline(t)
	if !ok {
		return 0
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		t.Fatalf("test wait deadline already exhausted (%s)", deadline.Format(time.RFC3339))
		return 0
	}
	return remaining
}
