package resourceguard

import (
	"os"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
)

var warmPollerOnce sync.Once

// warmNativePoller opens and closes os.DevNull once so Go's runtime netpoller
// (kqueue on macOS) is initialized before the first native descriptor snapshot.
func warmNativePoller() {
	warmPollerOnce.Do(func() {
		if f, err := os.Open(os.DevNull); err == nil {
			_ = f.Close()
		}
	})
}

func DescriptorCount(t testing.TB) int {
	t.Helper()
	warmNativePoller()
	sample := descriptors.ObserveNative()
	if !sample.Available {
		t.Fatal("process handle sample unavailable")
	}
	return sample.Count
}
