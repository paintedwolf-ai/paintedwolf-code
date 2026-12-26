package resourceguard

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/descriptors"
	"time"
)

// ManagedHandles is captured after test fixtures bind and compared after
// their teardown. Physical handles opened outside managed owners are checked
// separately by the isolated host suite.
type ManagedHandles struct{ snapshot descriptors.Snapshot }

func CaptureHandles() ManagedHandles {
	return ManagedHandles{snapshot: descriptors.Process().Snapshot()}
}
func (h ManagedHandles) Check() error {
	now := descriptors.Process().Snapshot()
	for class, before := range h.snapshot.ByClass {
		if now.ByClass[class] > before {
			return fmt.Errorf("engine descriptor lease imbalance in class %d: before %d, after %d", class, before, now.ByClass[class])
		}
	}
	return nil
}

// CheckSettled reports handles still held after limit. net/http closes a finished
// connection on its own goroutine after the reader sees the end of the body, and
// offers nothing to join, so a suite can return first.
func (h ManagedHandles) CheckSettled(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		err := h.Check()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
