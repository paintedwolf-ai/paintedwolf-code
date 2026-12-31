package execution

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfixtures "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

func enableIdleProbe(r *Runner) {
	r.idleProbe = make(chan chan bool)
	r.workerIdle = make(chan struct{}, 1)
}

func waitRunnerIdle(ctx context.Context, r *Runner) error {
	for {
		ack := make(chan bool, 1)
		select {
		case r.idleProbe <- ack:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case idle := <-ack:
			if idle {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func TestRunnerSleepsIdleAndWakesForCommittedScan(t *testing.T) {
	database := &scantest.CountedDB{Handle: testdbfixture.Open(t, "scan.db")}
	store := scanbase.NewSQLStore(database)
	scanner := &scanfixtures.MockScanner{}
	runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: scanner}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
	enableIdleProbe(runner)
	root := t.TempDir()
	snapshot := publishTestSnapshot(t, runner.Snapshots, root)
	terminal := make(chan api.CodeScan, 1)
	runner.OnTerminal = func(_ context.Context, scan api.CodeScan) { terminal <- scan }
	scantest.RunService(t, runner.Run)
	testutil.FailErr(t, "wait for startup idle", waitRunnerIdle(t.Context(), runner))
	if database.Writes.Load() == 0 {
		t.Fatal("runner startup pass did not touch storage")
	}
	scantest.AssertQuiet(t, database)
	testutil.FailErr(t, "insert scan after idle", store.Runs.Insert(t.Context(), api.CodeScan{
		ScanSource: api.ScanSource{SourceSnapshotID: snapshot},
		ID:         "wake-scan", CanonicalPath: root, ScannerID: scanner.ID(),
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	select {
	case scan := <-terminal:
		if scan.ID != "wake-scan" || scan.Status != api.CodeScanStatusComplete {
			t.Fatalf("committed demand completed as %+v", scan)
		}
	case <-t.Context().Done():
		t.Fatal("committed demand waited for the recovery sweep")
	}
	testutil.FailErr(t, "wait for post-scan idle", waitRunnerIdle(t.Context(), runner))
	scantest.AssertQuiet(t, database)
}

func TestDisabledRunnerSleepsAndSettingsWakeIt(t *testing.T) {
	database := &scantest.CountedDB{Handle: testdbfixture.Open(t, "scan.db")}
	store := scanbase.NewSQLStore(database)
	runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: &scanfixtures.MockScanner{}}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
	runner.Settings = disabledScannerSettings(t)
	enableIdleProbe(runner)
	scantest.RunService(t, runner.Run)
	testutil.FailErr(t, "wait for disabled startup idle", waitRunnerIdle(t.Context(), runner))
	if database.Writes.Load() == 0 {
		t.Fatal("disabled runner startup pass did not touch storage")
	}
	scantest.AssertQuiet(t, database)
	before := database.Reads.Load()
	on := true
	testutil.FailErr(t, "enable scanners", runner.Settings.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &on}))
	testutil.WaitFor(t, "the runner reads again", func() bool { return database.Reads.Load() > before })
	testutil.FailErr(t, "wait for enabled idle", waitRunnerIdle(t.Context(), runner))
	scantest.AssertQuiet(t, database)
}

// TestRunnerIdleRendezvousWaitsForPendingPassAfterWakeConsumed forces Runner.Run
// to pause right after waitForWork consumes the worker's wake notification and
// after activeWorkers reaches zero, proving the idle rendezvous does not return
// until the pending post-completion pass finishes and Runner.Run re-enters sleep.
func TestRunnerIdleRendezvousWaitsForPendingPassAfterWakeConsumed(t *testing.T) {
	database := &scantest.CountedDB{Handle: testdbfixture.Open(t, "scan.db")}
	store := scanbase.NewSQLStore(database)
	scanner := &scanfixtures.MockScanner{}
	runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: scanner}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
	enableIdleProbe(runner)

	var pauseNextWake atomic.Bool
	pausedAfterWake := make(chan struct{})
	releaseRunner := make(chan struct{})
	runner.afterWaitForWork = func() {
		if pauseNextWake.CompareAndSwap(true, false) {
			close(pausedAfterWake)
			<-releaseRunner
		}
	}

	root := t.TempDir()
	snapshot := publishTestSnapshot(t, runner.Snapshots, root)
	terminal := make(chan api.CodeScan, 1)
	runner.OnTerminal = func(_ context.Context, scan api.CodeScan) {
		pauseNextWake.Store(true)
		terminal <- scan
	}
	scantest.RunService(t, runner.Run)
	testutil.FailErr(t, "wait for startup idle", waitRunnerIdle(t.Context(), runner))

	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), api.CodeScan{
		ScanSource: api.ScanSource{SourceSnapshotID: snapshot},
		ID:         "forced-interleave-scan", CanonicalPath: root, ScannerID: scanner.ID(),
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	select {
	case scan := <-terminal:
		if scan.ID != "forced-interleave-scan" || scan.Status != api.CodeScanStatusComplete {
			t.Fatalf("scan completed as %+v", scan)
		}
	case <-t.Context().Done():
		t.Fatal("scan did not complete")
	}

	<-pausedAfterWake
	testutil.WaitFor(t, "worker exits after notifying wake", func() bool { return runner.activeWorkers.Load() == 0 })
	readsBefore, writesBefore := database.Reads.Load(), database.Writes.Load()

	idleDone := make(chan error, 1)
	go func() { idleDone <- waitRunnerIdle(t.Context(), runner) }()

	select {
	case err := <-idleDone:
		t.Fatalf("idle rendezvous returned while runner was paused before pending pass (err=%v)", err)
	default:
	}

	close(releaseRunner)
	testutil.FailErr(t, "wait for idle after release", <-idleDone)
	if database.Reads.Load() <= readsBefore || database.Writes.Load() <= writesBefore {
		t.Fatalf("idle rendezvous returned before pending pass ran: reads %d -> %d, writes %d -> %d",
			readsBefore, database.Reads.Load(), writesBefore, database.Writes.Load())
	}
	scantest.AssertQuiet(t, database)
}

func TestWaitForWorkRendezvousSignals(t *testing.T) {
	runner := &Runner{}
	enableIdleProbe(runner)

	// Wake ready rejects probe with false when select chooses probe.
	closedSettings := make(chan struct{})
	close(closedSettings)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if !wakeReady(canceled, nil, nil) {
		t.Fatal("wakeReady missed canceled ctx")
	}
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	if !wakeReady(t.Context(), wake, nil) {
		t.Fatal("wakeReady missed wake")
	}
	if !wakeReady(t.Context(), nil, closedSettings) {
		t.Fatal("wakeReady missed closed settings")
	}

	// Probe returns false when wakeReady is true concurrently with probe selection.
	sawReject := false
	for i := 0; i < 64 && !sawReject; i++ {
		ack := make(chan bool, 1)
		iterCtx, iterCancel := context.WithCancel(t.Context())
		senderDone := make(chan struct{})
		go func() {
			defer close(senderDone)
			select {
			case runner.idleProbe <- ack:
			case <-iterCtx.Done():
			}
		}()
		if runner.waitForWork(t.Context(), nil, closedSettings, time.Hour) {
			iterCancel()
			<-senderDone
			t.Fatal("waitForWork reported timer wake with closed settings")
		}
		iterCancel()
		<-senderDone
		select {
		case idle := <-ack:
			if idle {
				t.Fatal("waitForWork acked idle with closed settings")
			}
			sawReject = true
		default:
		}
	}

	// workerDone wakes waitForWork when activeWorkers drops to zero after wait started.
	waitCtx, cancelWait := context.WithCancel(t.Context())
	defer cancelWait()
	runner.activeWorkers.Store(1)
	done := make(chan bool, 1)
	go func() { done <- runner.waitForWork(waitCtx, nil, nil, time.Hour) }()
	idleDone := make(chan error, 1)
	go func() { idleDone <- waitRunnerIdle(t.Context(), runner) }()
	runner.workerDone()
	testutil.FailErr(t, "waitRunnerIdle after workerDone", <-idleDone)
	cancelWait()
	if <-done {
		t.Fatal("waitForWork reported timer wake on canceled ctx")
	}
}
