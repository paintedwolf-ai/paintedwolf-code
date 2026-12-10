// Package workcounttest checks the wake accounting of periodic engine loops.
package workcounttest

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
)

// CheckPeriodic runs inside a synctest bubble with an idle loop. Startup and
// cancellation must add no wakes, and each elapsed interval must add one.
func CheckPeriodic(t *testing.T, name string, period time.Duration, run func(context.Context) error) {
	t.Helper()
	wakes := workcount.For("periodic_wakes")
	start := wakes.Count(name)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	for want := int64(0); want <= 2; want++ {
		if want > 0 {
			time.Sleep(period)
		}
		synctest.Wait()
		if got := wakes.Count(name) - start; got != want {
			t.Fatalf("%s counted %d wakes after %d periods", name, got, want)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("%s exit = %v, want cancellation", name, err)
	}
	if got := wakes.Count(name) - start; got != 2 {
		t.Fatalf("%s counted %d wakes after cancellation", name, got)
	}
}
