//go:build darwin && arm64 && cgo

package inference

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestReadLiveMemoryUsesHostCounters(t *testing.T) {
	physical, err := unix.SysctlUint64("hw.memsize")
	testutil.FailErr(t, "read physical RAM capacity", err)
	snapshot, err := ReadLiveMemory()
	testutil.FailErr(t, "sample live macOS memory", err)
	if snapshot.AvailableBytes > physical {
		t.Fatalf("available %d exceeds physical RAM %d", snapshot.AvailableBytes, physical)
	}
}
