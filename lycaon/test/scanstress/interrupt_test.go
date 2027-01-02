//go:build scanstress

package scanstress

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// awaitEngineRunning blocks until this process owns a live engine descendant,
// so an interrupt lands inside real engine work rather than during startup.
func awaitEngineRunning(t *testing.T) {
	t.Helper()
	testutil.WaitFor(t, "an engine starts below the test", func() bool {
		return len(engineProcesses(descendants(processTable(t), os.Getpid()))) > 0
	})
}

// TestCancellationTerminatesEngineTree cancels a scan already executing engine
// work and requires the whole owned process tree and its run directory to go.
func TestCancellationTerminatesEngineTree(t *testing.T) {
	scanner := newScanner(t, "stress-cancel", scancatalog.RuntimePolicy{})
	project := writeCorpus(t, corpusSpec{Files: corpusFiles(), VulnPerFile: 3})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	obs := startObserver(t, 200*time.Millisecond)

	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := scanner.Run(ctx, scan.ScanRequest{ProjectDir: project, Categories: []api.ScanCategory{api.ScanCategorySAST}})
		errCh <- err
	}()

	awaitEngineRunning(t)
	workingDir := awaitEngineWorking(t, os.Getpid())
	engineBefore := engineProcesses(descendants(processTable(t), os.Getpid()))
	recordEngineProcesses(engineBefore)
	cancelAt := time.Now()
	cancel()

	runErr := <-errCh
	returnLatency := time.Since(cancelAt)
	samples := obs.finish()

	if !errors.Is(runErr, context.Canceled) {
		t.Errorf("canceled scan returned %v; an interrupted scan must report context.Canceled", runErr)
	}
	drain := awaitNoEngineProcesses(t)
	owned := obs.seenRunDirs()
	if workingDir != "" && !slices.Contains(owned, workingDir) {
		owned = append(owned, workingDir)
	}
	if len(owned) == 0 {
		t.Fatal("observer never attributed a run directory on the cancel path")
	}
	if leaked := survivingDirs(t, owned); len(leaked) > 0 {
		t.Errorf("run directories leaked on the cancel path: %v", leaked)
	}
	reportf(t, "engine_procs_at_cancel=%d ran_for=%s return_latency=%s drain=%s peak_rss_mib=%.1f owned_run_dirs=%d err=%v",
		len(engineBefore), cancelAt.Sub(start).Round(time.Second), returnLatency.Round(time.Millisecond),
		drain.Round(time.Millisecond), float64(peak(samples).AggregateRSS)/1024, len(owned), runErr)
}

// TestHardLimitTimeoutTerminatesEngineTree drives the scanner's own runtime
// policy to a hard limit shorter than this corpus needs, then requires an
// honest timeout and a fully reaped tree. The limit is derived from the
// measured baseline, not chosen to fire during startup.
func TestHardLimitTimeoutTerminatesEngineTree(t *testing.T) {
	project := writeCorpus(t, corpusSpec{Files: corpusFiles(), VulnPerFile: 3})
	hard := hardLimitWithinEngineWork(t, project)
	scanner := newScanner(t, "stress-timeout", scancatalog.RuntimePolicy{SoftLimitSec: max(1, hard/2), HardLimitSec: hard})

	obs := startObserver(t, 200*time.Millisecond)
	start := time.Now()
	_, err := scanner.Run(t.Context(), scan.ScanRequest{ProjectDir: project, Categories: []api.ScanCategory{api.ScanCategorySAST}})
	elapsed := time.Since(start)
	samples := obs.finish()

	var timeout *exec.TimeoutError
	if !errors.As(err, &timeout) || !timeout.CommandDeadline {
		t.Fatalf("scan under a %ds hard limit returned %v after %s; want the engine's own deadline", hard, err, elapsed)
	}
	if elapsed < time.Duration(hard)*time.Second {
		t.Fatalf("hard limit of %ds fired after %s", hard, elapsed)
	}
	// The engine must have been doing work when the limit fired.
	sawEngine := false
	for _, s := range samples {
		if s.EngineProcs > 0 {
			sawEngine = true
			break
		}
	}
	if !sawEngine {
		t.Fatal("hard limit fired before any engine process existed; the test measured startup, not a timeout")
	}
	overshoot := elapsed - time.Duration(hard)*time.Second
	drain := awaitNoEngineProcesses(t)
	owned := obs.seenRunDirs()
	if len(owned) == 0 {
		t.Fatal("observer never attributed a run directory on the timeout path")
	}
	if leaked := survivingDirs(t, owned); len(leaked) > 0 {
		t.Errorf("run directories leaked on the timeout path: %v", leaked)
	}
	reportf(t, "hard_limit_sec=%d elapsed=%s overshoot=%s drain=%s owned_run_dirs=%d err=%v",
		hard, elapsed.Round(time.Millisecond), overshoot.Round(time.Millisecond), drain.Round(time.Millisecond), len(owned), err)
}

// hardLimitWithinEngineWork times one unlimited scan of project and returns the
// whole-second limit at or below the midpoint between the first engine process
// and completion, so the limit binds during engine work at any engine speed.
// SCANSTRESS_HARD_LIMIT_SEC overrides the measurement.
func hardLimitWithinEngineWork(t *testing.T, project string) int {
	t.Helper()
	if v := os.Getenv("SCANSTRESS_HARD_LIMIT_SEC"); v != "" {
		var n int
		if _, err := fmtSscan(v, &n); err == nil && n > 0 {
			return n
		}
	}
	scanner := newScanner(t, "stress-timeout-baseline", scancatalog.RuntimePolicy{})
	obs := startObserver(t, 100*time.Millisecond)
	start := time.Now()
	_, err := scanner.Run(t.Context(), scan.ScanRequest{ProjectDir: project, Categories: []api.ScanCategory{api.ScanCategorySAST}})
	elapsed := time.Since(start)
	samples := obs.finish()
	if err != nil {
		t.Fatalf("baseline scan for the hard limit: %v", err)
	}
	engineAt := time.Duration(-1)
	for _, s := range samples {
		if s.EngineProcs > 0 {
			engineAt = s.At.Sub(start)
			break
		}
	}
	if engineAt < 0 {
		t.Fatalf("baseline scan finished in %s without an observed engine process", elapsed)
	}
	hard := int((engineAt + elapsed) / 2 / time.Second)
	if time.Duration(hard)*time.Second <= engineAt {
		t.Fatalf("engine phase %s..%s is too short for a whole-second hard limit; raise SCANSTRESS_FILES", engineAt, elapsed)
	}
	reportf(t, "baseline elapsed=%s engine_at=%s hard_limit_sec=%d",
		elapsed.Round(time.Millisecond), engineAt.Round(time.Millisecond), hard)
	return hard
}
