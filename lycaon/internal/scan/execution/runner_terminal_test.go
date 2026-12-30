package execution_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type terminalRecorder struct {
	mu    sync.Mutex
	scans []api.CodeScan
}

func (r *terminalRecorder) record(_ context.Context, scan api.CodeScan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scans = append(r.scans, scan)
}

func (r *terminalRecorder) snapshot() []api.CodeScan {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]api.CodeScan(nil), r.scans...)
}

func runTerminalRunner(t *testing.T, scanner scan.CodeScanner, runtime ...scancatalog.RuntimePolicy) []api.CodeScan {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")

	store := scan.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	cfg := scancfg.DefaultRunnerConfig()
	registry := &scantest.MockRegistry{Scanner: scanner}
	if len(runtime) > 0 {
		registry.Runtime = runtime[0]
	}
	runner := scanexecution.NewRunner(store, registry, scantest.DiscardIngester{}, cfg, nil)
	runner.Snapshots = coord.SnapshotStore()
	rec := &terminalRecorder{}
	runner.OnTerminal = rec.record

	dir := testProjectDir(t)
	created, err := coord.Enqueue(context.Background(), scan.EnqueueRequest{
		ProjectDir: dir,
		Categories: []api.ScanCategory{api.ScanCategorySecurity},
		HeadSHA:    "sha",
		Trigger:    api.ScanTriggerManual,
	})
	testutil.FailErr(t, "coord.Enqueue failed", err)
	if s, ok := scanner.(*slowSuccessScanner); ok {
		s.store = store
		s.scanID = created.ID
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = runner.Run(ctx) }()

	var scans []api.CodeScan
	testutil.WaitFor(t, "the runner reports the scan's terminal state", func() bool {
		scans = rec.snapshot()
		return len(scans) > 0
	})
	if scans[0].ID != created.ID {
		t.Fatalf("OnTerminal scan id = %q want %q", scans[0].ID, created.ID)
	}
	return scans
}

type deadlineScanner struct{}

func (deadlineScanner) ID() string { return "deadline" }

func (deadlineScanner) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySecurity}
}

func (deadlineScanner) Run(ctx context.Context, _ scan.ScanRequest) (*scanoutput.Result, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type slowSuccessScanner struct {
	store  *scan.SQLStore
	scanID string
}

func (*slowSuccessScanner) ID() string { return "slow-success" }

func (*slowSuccessScanner) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySecurity}
}

func (s *slowSuccessScanner) Run(ctx context.Context, _ scan.ScanRequest) (*scanoutput.Result, error) {
	for ctx.Err() == nil {
		if rec, err := s.store.Reads.Get(ctx, s.scanID); err == nil && rec != nil && rec.LongRunning {
			return &scanoutput.Result{}, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, ctx.Err()
}

func TestRunnerOnTerminalFiresOnComplete(t *testing.T) {
	scans := runTerminalRunner(t, &scantest.MockScanner{IDVal: "mock", Result: &scanoutput.Result{FindingsCount: 3}})
	if scans[0].Status != api.CodeScanStatusComplete {
		t.Fatalf("status = %q want complete", scans[0].Status)
	}
	if scans[0].FindingsCount != 3 {
		t.Fatalf("findings = %d want 3", scans[0].FindingsCount)
	}
}

func TestRunnerOnTerminalFiresOnFailure(t *testing.T) {
	scans := runTerminalRunner(t, &scantest.MockScanner{IDVal: "mock", Err: errors.New("engine exploded")})
	if scans[0].Status != api.CodeScanStatusFailed {
		t.Fatalf("status = %q want failed", scans[0].Status)
	}
	if scans[0].Error == "" {
		t.Fatal("expected error message on failed scan")
	}
}

func TestRunnerHardRuntimeLimitIsTerminalWithoutRetry(t *testing.T) {
	scans := runTerminalRunner(t, deadlineScanner{}, scancatalog.RuntimePolicy{
		SoftLimitSec: 1, HardLimitSec: 1, CPUUnits: 1, Parallelism: 1,
	})
	if len(scans) != 1 {
		t.Fatalf("terminal callbacks = %d want 1", len(scans))
	}
	if scans[0].Status != api.CodeScanStatusTimedOut {
		t.Fatalf("status = %q want timed_out", scans[0].Status)
	}
	if scans[0].Attempt != 1 {
		t.Fatalf("attempt = %d want 1", scans[0].Attempt)
	}
}

func TestRunnerSoftRuntimeLimitPersistsLongRunningState(t *testing.T) {
	scans := runTerminalRunner(t, &slowSuccessScanner{}, scancatalog.RuntimePolicy{
		SoftLimitSec: 1, HardLimitSec: 0, CPUUnits: 1, Parallelism: 1,
	})
	got := scans[0]
	if got.Status != api.CodeScanStatusComplete {
		t.Fatalf("status = %q want complete", got.Status)
	}
	if !got.LongRunning || got.LongRunningAt == nil {
		t.Fatalf("long-running state = %#v", got)
	}
	if got.Runtime == nil || got.Runtime.SoftLimitMs != 1000 || got.Runtime.HardLimitMs != 0 {
		t.Fatalf("runtime = %#v", got.Runtime)
	}
	if got.StartedAt == nil {
		t.Fatal("started_at not persisted")
	}
}

type unreadSelectionRegistry struct {
	*scantest.MockRegistry
	unread error
}

func (r *unreadSelectionRegistry) SelectForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) scan.Selection {
	if r.unread != nil {
		return scan.UnreadSelection(nil, r.unread)
	}
	return scan.SelectedScanners(ctx, r.MockRegistry, projectDir, categories...)
}

func TestRunnerFailsWithSelectionUnreadWhenSelectionCannotBeRead(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	store := scan.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	reg := &unreadSelectionRegistry{
		MockRegistry: &scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "mock"}},
	}
	runner := scanexecution.NewRunner(store, reg, scantest.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = coord.SnapshotStore()
	rec := &terminalRecorder{}
	runner.OnTerminal = rec.record

	dir := testProjectDir(t)
	created, err := coord.Enqueue(context.Background(), scan.EnqueueRequest{
		ProjectDir: dir,
		Categories: []api.ScanCategory{api.ScanCategorySecurity},
		HeadSHA:    "sha",
		Trigger:    api.ScanTriggerManual,
	})
	testutil.FailErr(t, "coord.Enqueue failed", err)
	reg.unread = errors.New("broken scanner config")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = runner.Run(ctx) }()

	var scans []api.CodeScan
	testutil.WaitFor(t, "the runner reports unread selection failure", func() bool {
		scans = rec.snapshot()
		return len(scans) > 0
	})
	if scans[0].ID != created.ID || scans[0].Status != api.CodeScanStatusFailed {
		t.Fatalf("scan = %+v, want failed %s", scans[0], created.ID)
	}
	if scans[0].FailureCode != scan.FailureSelectionUnread {
		t.Fatalf("failure code = %q, want %q", scans[0].FailureCode, scan.FailureSelectionUnread)
	}
}
