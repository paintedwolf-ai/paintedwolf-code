package testutil

import (
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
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
	lead, err := parseReportLead(os.Getenv(reportLeadEnv))
	if err != nil {
		t.Fatalf("%s=%q is not a lead in seconds", reportLeadEnv, os.Getenv(reportLeadEnv))
		return time.Time{}, false
	}
	return deadline.Add(-lead), true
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

// SuiteDeadline returns when a TestMain cleanup bounded by the test binary's
// shared run deadline should give up, since testing.M.Run stops Go's timeout
// alarm before returning. It anchors the binary's -test.timeout at started,
// less the runner's report lead. ok is false when no positive timeout is set.
func SuiteDeadline(started time.Time) (time.Time, bool) {
	timeout, ok := binaryTestTimeout(flag.CommandLine, os.Args[1:])
	if !ok {
		return time.Time{}, false
	}
	return suiteDeadlineFrom(started, timeout, os.Getenv(reportLeadEnv))
}

func suiteDeadlineFrom(started time.Time, timeout time.Duration, leadEnv string) (time.Time, bool) {
	if timeout <= 0 {
		return time.Time{}, false
	}
	deadline := started.Add(timeout)
	lead, err := parseReportLead(leadEnv)
	if err != nil {
		return deadline, true
	}
	return deadline.Add(-lead), true
}

func binaryTestTimeout(fs *flag.FlagSet, args []string) (time.Duration, bool) {
	if fs != nil && fs.Parsed() {
		if f := fs.Lookup("test.timeout"); f != nil {
			if getter, ok := f.Value.(flag.Getter); ok {
				if d, ok := getter.Get().(time.Duration); ok && d > 0 {
					return d, true
				}
				return 0, false
			}
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		var raw string
		switch {
		case strings.HasPrefix(arg, "-test.timeout="):
			raw = strings.TrimPrefix(arg, "-test.timeout=")
		case strings.HasPrefix(arg, "--test.timeout="):
			raw = strings.TrimPrefix(arg, "--test.timeout=")
		case (arg == "-test.timeout" || arg == "--test.timeout") && i+1 < len(args):
			i++
			raw = args[i]
		default:
			continue
		}
		d, err := time.ParseDuration(raw)
		if err == nil && d > 0 {
			return d, true
		}
		return 0, false
	}
	return 0, false
}

func parseReportLead(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(seconds) || seconds < 0 || seconds*float64(time.Second) >= 1<<63 {
		return 0, fmt.Errorf("invalid lead %q", raw)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
