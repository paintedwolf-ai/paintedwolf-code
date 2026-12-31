package repochange

import (
	"testing"
	"time"
)

// reportLimit bounds how long a test waits for a report of a real change.
const reportLimit = 15 * time.Second

// reportRetry leaves a delivered change time to arrive before the next attempt.
const reportRetry = time.Second

// AwaitReport makes a change on disk and waits until the platform's watch has
// reported it. macOS can drop a change without a word, so there the change is
// made again, with the next attempt number, until one is reported. A watch that
// proves its delivery gets a single attempt.
func AwaitReport(t testing.TB, step string, change func(attempt int), reported func() bool, state func() string) {
	t.Helper()
	deadline := time.NewTimer(reportLimit)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	retry := time.NewTicker(reportRetry)
	defer retry.Stop()
	attempts := 1
	change(0)
	for !reported() {
		select {
		case <-poll.C:
		case <-retry.C:
			if !PlatformBarrierOrdered {
				change(attempts)
				attempts++
			}
		case <-deadline.C:
			t.Fatalf("%s: no report of %d attempts within %v (%s)", step, attempts, reportLimit, state())
		case <-t.Context().Done():
			t.Fatalf("%s: the test ended before a report (%s)", step, state())
		}
	}
}
