package resourceguard

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/descriptors"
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
