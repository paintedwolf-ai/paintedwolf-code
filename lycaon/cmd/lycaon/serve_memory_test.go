package main

import (
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"testing"
)

func preserveCollectorSettings(t *testing.T) {
	t.Helper()
	percent, limit := debug.SetGCPercent(100), debug.SetMemoryLimit(math.MaxInt64)
	t.Cleanup(func() {
		debug.SetGCPercent(percent)
		debug.SetMemoryLimit(limit)
	})
}

// The room before the next collection stays a share of the live heap, however
// much the engine has in use.
func TestServeCollectionRoomFollowsTheLiveHeap(t *testing.T) {
	preserveCollectorSettings(t)
	t.Setenv("GOGC", "")
	applyServeGCPercent()
	if limit := debug.SetMemoryLimit(-1); limit != math.MaxInt64 {
		t.Fatalf("a fixed memory limit of %d bytes is in force", limit)
	}
	for _, inUse := range []int{16 << 20, 96 << 20} {
		held := make([]byte, inUse)
		runtime.GC()
		samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/gc/heap/goal:bytes"}}
		metrics.Read(samples)
		runtime.KeepAlive(held)
		live, goal := samples[0].Value.Uint64(), samples[1].Value.Uint64()
		if live < uint64(inUse) {
			t.Fatalf("live heap = %d, want at least the %d bytes in use", live, inUse)
		}
		// Stacks and globals add a little to the share of the live heap.
		share, want := float64(goal-live)/float64(live), float64(serveGCPercent)/100
		if share < want-0.01 || share > want+0.1 {
			t.Errorf("with %d bytes live the next collection starts after %.2f of them, want about %.2f", live, share, want)
		}
	}
}

func TestServeKeepsAnExplicitCollectorSetting(t *testing.T) {
	preserveCollectorSettings(t)
	debug.SetGCPercent(80)
	t.Setenv("GOGC", "80")
	applyServeGCPercent()
	if got := debug.SetGCPercent(80); got != 80 {
		t.Fatalf("collector percent = %d, want the explicit 80", got)
	}
}
