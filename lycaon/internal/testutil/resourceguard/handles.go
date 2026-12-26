package resourceguard

import (
	"context"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// DefaultHandleSettle is how long leak-checked suites wait for in-flight
// descriptor leases (such as closing HTTP connections) to be released.
const DefaultHandleSettle = 5 * time.Second

// ManagedHandles is captured after test fixtures bind and compared after
// their teardown. Physical handles opened outside managed owners are checked
// separately by the isolated host suite.
type ManagedHandles struct{ snapshot descriptors.Snapshot }

func CaptureHandles() ManagedHandles {
	return ManagedHandles{snapshot: descriptors.Process().Snapshot()}
}

// Wait blocks until all descriptor classes return to or below the captured
// baseline, waking on each lease release. If leases remain held after timeout,
// it returns an error naming the imbalanced class and how long it waited.
func (h ManagedHandles) Wait(timeout time.Duration) error {
	started := time.Now()
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}
	defer cancel()

	now, err := descriptors.Process().WaitUntilReturned(ctx, h.snapshot)
	if err == nil {
		return nil
	}
	waited := time.Since(started)
	if timeout <= 0 {
		waited = 0
	} else if waited >= time.Millisecond {
		waited = waited.Round(time.Millisecond)
	}
	for class, before := range h.snapshot.ByClass {
		if now.ByClass[class] > before {
			return fmt.Errorf(
				"engine descriptor lease imbalance in %s: before %d, after %d (waited %s)",
				descriptors.Class(class), before, now.ByClass[class], waited,
			)
		}
	}
	return nil
}
