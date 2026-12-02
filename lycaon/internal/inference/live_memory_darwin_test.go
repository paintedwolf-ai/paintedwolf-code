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

func TestUnifiedMemorySnapshot(t *testing.T) {
	const pageBytes = 16 << 10
	for _, tc := range []struct {
		name              string
		free, fileBacked  uint64
		speculative, want uint64
		pressure          MemoryPressure
	}{
		{name: "speculative pages counted once", free: 13, fileBacked: 20, speculative: 10, want: 23},
		{name: "normal pressure with a large file cache", free: 65536, fileBacked: 851968, speculative: 16384, want: 901120},
		{name: "file cache does not clear pressure", free: 13, fileBacked: 20, speculative: 10, want: 23, pressure: PressureWarning},
		{name: "concurrent counter changes cannot underflow", free: 13, fileBacked: 2, speculative: 10, want: 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := unifiedMemorySnapshot(pageBytes, tc.free, tc.fileBacked, tc.speculative, tc.pressure)
			want := LiveMemory{AvailableBytes: tc.want * pageBytes, Pressure: tc.pressure}
			if got != want {
				t.Fatalf("live memory = %+v, want %+v", got, want)
			}
		})
	}
}
