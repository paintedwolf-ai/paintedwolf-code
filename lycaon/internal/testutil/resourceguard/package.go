// Package resourceguard checks for goroutines a package suite leaves running.
//
// Retained heap is not checked here: a byte threshold cannot tell a leak from a
// bounded cache. Leaks of owned objects are caught by reachability checks on
// those objects, and runaway memory by the per-process RSS ceiling.
package resourceguard

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/descriptors"
	"os"
	"runtime"
	"runtime/pprof"
	"time"
)

// Budget bounds goroutines still running after test cleanup.
type Budget struct {
	Goroutines    int
	NativeHandles *int
	// Settle is how long cleanup may keep stopping goroutines before the
	// remainder counts as leaked; zero means one minute.
	Settle time.Duration
}

// Run preserves assertion failures and checks successful suites after cleanup settles.
func Run(m interface{ Run() int }, budget Budget) int {
	handles := CaptureHandles()
	var before descriptors.Observation
	if budget.NativeHandles != nil {
		warmNativePoller()
		before = descriptors.ObserveNative()
	}
	goroutines := runtime.NumGoroutine()
	code := m.Run()
	if code != 0 {
		return code
	}
	settle := budget.Settle
	if settle == 0 {
		settle = time.Minute
	}
	deadline := time.Now().Add(settle)
	if budget.NativeHandles != nil {
		if handleErr := handles.Wait(time.Until(deadline)); handleErr != nil {
			fmt.Fprintln(os.Stderr, handleErr)
			fmt.Fprintf(os.Stderr, "package resource budget exceeded: goroutines %d/%d\n", runtime.NumGoroutine()-goroutines, budget.Goroutines)
			_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
			return 1
		}
	}
	for {
		growth := runtime.NumGoroutine() - goroutines
		var handleErr error
		if budget.NativeHandles != nil {
			handleErr = handles.Wait(0)
			if actual := descriptors.ObserveNative(); handleErr == nil {
				if !actual.Available || !before.Available {
					handleErr = fmt.Errorf("native handle census unavailable")
				} else if delta := actual.Count - before.Count; delta > *budget.NativeHandles {
					handleErr = fmt.Errorf("native handle growth %d exceeds %d (before %d, after %d)", delta, *budget.NativeHandles, before.Count, actual.Count)
				}
			}
		}
		if growth <= budget.Goroutines && handleErr == nil {
			return 0
		}
		if time.Now().After(deadline) {
			if handleErr != nil {
				fmt.Fprintln(os.Stderr, handleErr)
			}
			fmt.Fprintf(os.Stderr, "package resource budget exceeded: goroutines %d/%d\n", growth, budget.Goroutines)
			_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
			return 1
		}
		time.Sleep(50 * time.Millisecond)
	}
}
