package repochange

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestMain holds a process-wide watcher lifetime lease for the duration of the
// package binary so repochange_test cases that acquire and release their own
// lease cannot retire the shared debouncer ahead of shuffled repochange tests.
func TestMain(m *testing.M) {
	started := time.Now()
	release := AcquireWatcherLifetime()
	code := m.Run()
	ctx := context.Background()
	var cancel context.CancelFunc
	if deadline, ok := testutil.SuiteDeadline(started); ok {
		ctx, cancel = context.WithDeadline(ctx, deadline)
	}
	err := release(ctx)
	if cancel != nil {
		cancel()
	}
	if err != nil {
		panic(fmt.Errorf("release repository-change test suite: %w", err))
	}
	os.Exit(code)
}
