//go:build scanstress

package scanstress

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// openFDs counts this process's open file descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("lsof", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		// lsof exits non-zero when some entries are unreadable; the count still holds.
		if len(out) == 0 {
			t.Fatalf("lsof: %v", err)
		}
	}
	lines := 0
	for _, b := range out {
		if b == '\n' {
			lines++
		}
	}
	return lines - 1
}

func repeatCount() int {
	if v := os.Getenv("SCANSTRESS_REPEATS"); v != "" {
		var n int
		if _, err := fmtSscan(v, &n); err == nil && n > 0 {
			return n
		}
	}
	return 6
}

// TestRepeatedInterruptsStayBounded cancels the same scanner repeatedly and
// checks that per-run host resources do not accumulate: goroutines, file
// descriptors, engine processes, and run directories.
func TestRepeatedInterruptsStayBounded(t *testing.T) {
	scanner := newScanner(t, "stress-repeat", scancatalog.RuntimePolicy{})
	project := writeCorpus(t, corpusSpec{Files: corpusFiles(), VulnPerFile: 3})

	var allRunDirs []string

	// One interrupted run first, so lazily allocated resources exist before the baseline.
	func() {
		warmCtx, warmCancel := context.WithCancel(t.Context())
		defer warmCancel()
		warmObs := startObserver(t, 200*time.Millisecond)
		defer warmObs.finish()
		warmDone := make(chan error, 1)
		go func() {
			_, err := scanner.Run(warmCtx, scan.ScanRequest{ProjectDir: project, Categories: []api.ScanCategory{api.ScanCategorySAST}})
			warmDone <- err
		}()
		awaitEngineRunning(t)
		warmDir := awaitEngineWorking(t, os.Getpid())
		warmCancel()
		if err := testutil.Receive(t, "warm-up scan returns after cancellation", warmDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("warm-up canceled scan returned %v, want context.Canceled", err)
		}
		awaitNoEngineProcesses(t)
		warmObs.finish()
		owned := warmObs.seenRunDirs()
		if !slices.Contains(owned, warmDir) {
			owned = append(owned, warmDir)
		}
		allRunDirs = append(allRunDirs, owned...)
	}()
	runtime.GC()

	baseGoroutines := runtime.NumGoroutine()
	baseFDs := openFDs(t)

	for i := 0; i < repeatCount(); i++ {
		func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			obs := startObserver(t, 150*time.Millisecond)
			defer obs.finish()
			done := make(chan error, 1)
			go func() {
				_, err := scanner.Run(ctx, scan.ScanRequest{ProjectDir: project, Categories: []api.ScanCategory{api.ScanCategorySAST}})
				done <- err
			}()
			awaitEngineRunning(t)
			workingDir := awaitEngineWorking(t, os.Getpid())
			cancel()
			if err := testutil.Receive(t, "repeated scan returns after cancellation", done); !errors.Is(err, context.Canceled) {
				t.Errorf("iteration %d: canceled scan returned %v, want context.Canceled", i, err)
			}
			awaitNoEngineProcesses(t)
			obs.finish()
			owned := obs.seenRunDirs()
			if !slices.Contains(owned, workingDir) {
				owned = append(owned, workingDir)
			}
			allRunDirs = append(allRunDirs, owned...)
		}()
	}

	// Sampling goroutines wind down after their observers finish; a leak never does.
	var endGoroutines, endFDs int
	testutil.WaitFor(t, "goroutines and descriptors return to under one per run", func() bool {
		runtime.GC()
		endGoroutines, endFDs = runtime.NumGoroutine(), openFDs(t)
		return endGoroutines-baseGoroutines < repeatCount() && endFDs-baseFDs < repeatCount()
	})

	leaked := survivingDirs(t, allRunDirs)
	if len(leaked) > 0 {
		t.Errorf("run directories accumulated across %d interrupted scans: %v", repeatCount(), leaked)
	}
	// Sampling goroutines are transient; a per-iteration slope is what matters.
	goroutineSlope := float64(endGoroutines-baseGoroutines) / float64(repeatCount())
	fdSlope := float64(endFDs-baseFDs) / float64(repeatCount())
	reportf(t, "repeats=%d goroutines %d->%d (slope %.2f/run) fds %d->%d (slope %.2f/run) run_dirs_seen=%d leaked=%d",
		repeatCount(), baseGoroutines, endGoroutines, goroutineSlope, baseFDs, endFDs, fdSlope, len(allRunDirs), len(leaked))
	if goroutineSlope >= 1 {
		t.Errorf("goroutines grew by %.2f per interrupted scan (%d -> %d)", goroutineSlope, baseGoroutines, endGoroutines)
	}
	if fdSlope >= 1 {
		t.Errorf("file descriptors grew by %.2f per interrupted scan (%d -> %d)", fdSlope, baseFDs, endFDs)
	}
}
