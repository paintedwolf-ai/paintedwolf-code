package portablepython

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stubRuntime struct {
	executeFn func(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error)
	closeFn   func(ctx context.Context) error
	manifest  *pythonruntime.ImageManifest
}

func (r *stubRuntime) Execute(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	if r.executeFn != nil {
		return r.executeFn(ctx, inv)
	}
	return &pythonruntime.ExecutionResult{
		ExecutionID:     inv.ExecutionID,
		Backend:         pythonruntime.BackendWazeroInterpreter,
		ExitCode:        0,
		CleanCompletion: true,
	}, nil
}

func (r *stubRuntime) Info() pythonruntime.RuntimeInfo {
	return pythonruntime.RuntimeInfo{Backend: pythonruntime.BackendWazeroInterpreter}
}

func (r *stubRuntime) Manifest() *pythonruntime.ImageManifest {
	if r.manifest != nil {
		return r.manifest
	}
	return &pythonruntime.ImageManifest{ImageID: "stub-image"}
}

func (r *stubRuntime) ImportAudit() *pythonruntime.ImportAuditReport {
	return &pythonruntime.ImportAuditReport{Passed: true}
}

func (r *stubRuntime) Close(ctx context.Context) error {
	if r.closeFn != nil {
		return r.closeFn(ctx)
	}
	return nil
}

type blockingReceiptStore struct {
	entered chan struct{}
	release chan struct{}
	onSave  func()
	done    atomic.Bool
}

func (s *blockingReceiptStore) SavePythonReceipt(_ context.Context, _ pythonevidence.PythonReceipt) error {
	if s.entered != nil {
		close(s.entered)
	}
	if s.release != nil {
		<-s.release
	}
	if s.onSave != nil {
		s.onSave()
	}
	s.done.Store(true)
	return nil
}

func (s *blockingReceiptStore) LoadPythonReceipt(_ context.Context, _ string) (pythonevidence.PythonReceipt, string, error) {
	return pythonevidence.PythonReceipt{}, "", os.ErrNotExist
}

type blockingPreviewRegistry struct {
	mu           sync.Mutex
	entered      chan struct{}
	release      chan struct{}
	unregEntered chan struct{}
	unregRelease chan struct{}
	registered   []pythonadmission.PreviewListenerRecord
	unregistered []string
	onUnregister func()
}

func (r *blockingPreviewRegistry) RegisterPreviewJob(_ context.Context, rec pythonadmission.PreviewListenerRecord) error {
	r.mu.Lock()
	r.registered = append(r.registered, rec)
	r.mu.Unlock()
	if r.entered != nil {
		close(r.entered)
	}
	if r.release != nil {
		<-r.release
	}
	return nil
}

func (r *blockingPreviewRegistry) UnregisterPreviewJob(_ context.Context, jobID string, _ pythonadmission.PreviewListenerRecord) error {
	r.mu.Lock()
	r.unregistered = append(r.unregistered, jobID)
	onUnreg := r.onUnregister
	unregEntered := r.unregEntered
	unregRelease := r.unregRelease
	r.mu.Unlock()
	if onUnreg != nil {
		onUnreg()
	}
	if unregEntered != nil {
		close(unregEntered)
	}
	if unregRelease != nil {
		<-unregRelease
	}
	return nil
}

func (r *blockingPreviewRegistry) lastRegistered() (pythonadmission.PreviewListenerRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.registered) == 0 {
		return pythonadmission.PreviewListenerRecord{}, false
	}
	return r.registered[len(r.registered)-1], true
}

func (r *blockingPreviewRegistry) unregisteredCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.unregistered)
}

func newLifecycleTestService(t *testing.T, rt pythonruntime.Runtime, receiptStore pythonevidence.ReceiptStore, jobReg pythonadmission.SessionJobRegistry) (*Service, string) {
	t.Helper()
	scratchDir := filepath.Join(t.TempDir(), "owned-scratch")
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		testutil.FailErr(t, "create owned scratch dir", err)
	}
	if jobReg == nil {
		jobReg = pythonadmission.NewMemorySessionJobRegistry()
	}
	clk := pythonruntime.NewSystemClock()
	screener := pythonevidence.TestSecretScreener{}
	retained := pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
		Screener: screener,
		Now:      clk.Now,
	})
	return &Service{
		imageDir:        t.TempDir(),
		ownedScratch:    scratchDir,
		runtime:         rt,
		runtimeManifest: &pythonruntime.ImageManifest{ImageID: "lifecycle-test-image"},
		catalogManifest: pythoncatalog.ImageManifest{ImageID: "lifecycle-test-image", PackagesRoot: "packages"},
		clock:           clk,
		jobRegistry:     jobReg,
		screener:        screener,
		retainedStore:   retained,
		receiptStore:    receiptStore,
		inlineBudget:    DefaultInlineBudgetBytes,
		activePreviews:  make(map[string]*pythonadmission.PreviewListener),
	}, scratchDir
}

func TestServiceCloseDrainsThroughFinalizationAndReleasesScratchLast(t *testing.T) {
	ctx := t.Context()

	finalizing := make(chan struct{})
	releaseFinalization := make(chan struct{})
	runtimeCloseEntered := make(chan struct{})
	var scratchExistedAtSave atomic.Bool

	var svc *Service
	var scratchDir string

	receiptStore := &blockingReceiptStore{
		entered: finalizing,
		release: releaseFinalization,
		onSave: func() {
			if _, err := os.Stat(scratchDir); err == nil {
				scratchExistedAtSave.Store(true)
			}
		},
	}
	rt := &stubRuntime{
		closeFn: func(_ context.Context) error {
			// Verify no lifecycle lock is held across Runtime.Close.
			if _, err := svc.ExecuteTool(ctx, ToolRequest{Mode: pythonruntime.ModeCode, Code: "pass"}); !errors.Is(err, pythonruntime.ErrRuntimeClosed) {
				t.Errorf("ExecuteTool inside Runtime.Close: got err=%v, want ErrRuntimeClosed", err)
			}
			close(runtimeCloseEntered)
			return nil
		},
	}
	svc, scratchDir = newLifecycleTestService(t, rt, receiptStore, nil)

	execDone := make(chan struct{})
	var (
		execResp *ToolResponse
		execErr  error
	)
	go func() {
		defer close(execDone)
		execResp, execErr = svc.ExecuteTool(ctx, ToolRequest{
			SessionID: "sess-drain-barrier",
			Mode:      pythonruntime.ModeCode,
			Code:      "print('ok')",
		})
	}()

	testutil.AwaitClosed(t, "invocation enters finalizeResponse receipt save", finalizing)

	closeDone := make(chan struct{})
	var closeErr error
	go func() {
		defer close(closeDone)
		closeErr = svc.Close(ctx)
	}()

	testutil.AwaitClosed(t, "Close reaches Runtime.Close and waits at drain barrier", runtimeCloseEntered)

	select {
	case <-closeDone:
		t.Fatal("Close returned while finalizeResponse was still held")
	default:
	}

	if _, err := os.Stat(scratchDir); err != nil {
		t.Fatalf("ownedScratch removed before finalization finished: %v", err)
	}

	// Late admission must fail closed across every route once Close begins,
	// including early pip, help, and CLI routes before WASI dispatch.
	lateCases := []struct {
		name string
		req  ToolRequest
	}{
		{name: "code", req: ToolRequest{Mode: pythonruntime.ModeCode, Code: "pass"}},
		{name: "pip", req: ToolRequest{Mode: pythonruntime.ModeModule, Module: "pip", Args: []string{"list"}}},
		{name: "help", req: ToolRequest{Mode: pythonruntime.ModeModule, Module: "portablepython.help"}},
		{name: "cli", req: ToolRequest{Mode: pythonruntime.ModeCLI, CLI: "demo"}},
	}
	for _, tc := range lateCases {
		if _, err := svc.ExecuteTool(ctx, tc.req); !errors.Is(err, pythonruntime.ErrRuntimeClosed) {
			t.Fatalf("late admission (%s) during Close: got err=%v, want ErrRuntimeClosed", tc.name, err)
		}
	}

	close(releaseFinalization)

	testutil.AwaitClosed(t, "Close completes after finalization releases", closeDone)
	testutil.AwaitClosed(t, "ExecuteTool finishes after finalization releases", execDone)

	testutil.FailErr(t, "svc.Close", closeErr)
	testutil.FailErr(t, "ExecuteTool", execErr)
	if !receiptStore.done.Load() {
		t.Fatal("Close returned before SavePythonReceipt finished")
	}
	if !scratchExistedAtSave.Load() {
		t.Fatal("ownedScratch was missing during SavePythonReceipt; must be removed last")
	}
	if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ownedScratch still exists after Close: stat err=%v", err)
	}
	if execResp == nil || execResp.ReceiptID == "" || execResp.EvidenceSummary == nil {
		t.Fatalf("expected finalized ToolResponse with ReceiptID and EvidenceSummary, got %+v", execResp)
	}
}

func TestServiceCloseCancelsActiveExecutionBeforeWaiting(t *testing.T) {
	ctx := t.Context()

	execEntered := make(chan struct{})
	var observedCtxErr error
	rt := &stubRuntime{
		executeFn: func(execCtx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
			close(execEntered)
			<-execCtx.Done()
			observedCtxErr = execCtx.Err()
			return &pythonruntime.ExecutionResult{
				ExecutionID:     inv.ExecutionID,
				Backend:         pythonruntime.BackendWazeroInterpreter,
				ExitCode:        1,
				CleanCompletion: false,
				Stop:            &pythonruntime.TerminalStop{Code: pythonruntime.StopCancelled},
			}, nil
		},
	}
	svc, _ := newLifecycleTestService(t, rt, nil, nil)

	execDone := make(chan struct{})
	var (
		execResp *ToolResponse
		execErr  error
	)
	go func() {
		defer close(execDone)
		execResp, execErr = svc.ExecuteTool(ctx, ToolRequest{
			Mode: pythonruntime.ModeCode,
			Code: "while True: pass",
		})
	}()

	testutil.AwaitClosed(t, "active execution enters runtime.Execute", execEntered)

	testutil.FailErr(t, "svc.Close", svc.Close(ctx))
	testutil.AwaitClosed(t, "ExecuteTool completes after Close", execDone)
	testutil.FailErr(t, "ExecuteTool", execErr)

	if !errors.Is(observedCtxErr, context.Canceled) {
		t.Fatalf("active execution context error = %v, want context.Canceled", observedCtxErr)
	}
	if execResp == nil || execResp.CleanCompletion || execResp.Stop == nil || execResp.Stop.Code != pythonruntime.StopCancelled {
		t.Fatalf("expected non-clean StopCancelled response, got %+v", execResp)
	}
}

func TestServiceCloseConcurrentCallersShareCompletionAndError(t *testing.T) {
	ctx := t.Context()

	finalizing := make(chan struct{})
	releaseFinalization := make(chan struct{})
	runtimeCloseEntered := make(chan struct{})
	errCloseBoom := errors.New("synthetic runtime close failure")

	receiptStore := &blockingReceiptStore{
		entered: finalizing,
		release: releaseFinalization,
	}
	rt := &stubRuntime{
		closeFn: func(_ context.Context) error {
			close(runtimeCloseEntered)
			return errCloseBoom
		},
	}
	svc, _ := newLifecycleTestService(t, rt, receiptStore, nil)

	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		_, _ = svc.ExecuteTool(ctx, ToolRequest{
			SessionID: "sess-concurrent-close",
			Mode:      pythonruntime.ModeCode,
			Code:      "print('ok')",
		})
	}()

	testutil.AwaitClosed(t, "invocation enters finalizeResponse", finalizing)

	const closers = 6
	errs := make([]error, closers)
	returned := make(chan int, closers)
	var wg sync.WaitGroup
	wg.Add(closers)
	for i := range closers {
		go func(idx int) {
			defer wg.Done()
			errs[idx] = svc.Close(ctx)
			returned <- idx
		}(i)
	}

	testutil.AwaitClosed(t, "primary Close reaches Runtime.Close", runtimeCloseEntered)

	select {
	case idx := <-returned:
		t.Fatalf("concurrent Close caller %d returned before drain barrier released", idx)
	default:
	}

	close(releaseFinalization)
	wg.Wait()
	testutil.AwaitClosed(t, "ExecuteTool exits after drain", execDone)

	for i, err := range errs {
		if !errors.Is(err, errCloseBoom) {
			t.Fatalf("concurrent Close[%d] error = %v, want %v", i, err, errCloseBoom)
		}
	}
	for i := range 2 {
		if err := svc.Close(ctx); !errors.Is(err, errCloseBoom) {
			t.Fatalf("sequential repeat Close[%d] error = %v, want %v", i, err, errCloseBoom)
		}
	}
}

func TestServiceClosePreviewRegistrationOverlapLeavesNoLiveListener(t *testing.T) {
	ctx := t.Context()

	regEntered := make(chan struct{})
	releaseReg := make(chan struct{})
	runtimeCloseEntered := make(chan struct{})

	var svc *Service
	reg := &blockingPreviewRegistry{
		entered: regEntered,
		release: releaseReg,
		onUnregister: func() {
			// Calling ActivePreviewJobs inside UnregisterPreviewJob proves previewMu
			// is not held across PreviewListener.Stop callbacks.
			_ = svc.ActivePreviewJobs()
		},
	}
	rt := &stubRuntime{
		closeFn: func(_ context.Context) error {
			close(runtimeCloseEntered)
			return nil
		},
	}
	svc, _ = newLifecycleTestService(t, rt, nil, reg)

	execDone := make(chan struct{})
	var execErr error
	go func() {
		defer close(execDone)
		_, execErr = svc.ExecuteTool(ctx, ToolRequest{
			Mode:   pythonruntime.ModeModule,
			Module: "http.server",
			Args:   []string{"0"},
			Policy: func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
				return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
			},
		})
	}()

	testutil.AwaitClosed(t, "preview listener binds and enters RegisterPreviewJob", regEntered)
	rec, ok := reg.lastRegistered()
	if !ok || rec.Address == "" {
		t.Fatalf("expected bound preview address in RegisterPreviewJob, got %+v", rec)
	}

	closeDone := make(chan struct{})
	var closeErr error
	go func() {
		defer close(closeDone)
		closeErr = svc.Close(ctx)
	}()

	// Runtime.Close runs strictly after Close snapshots activePreviews and sets
	// previewsClosed, so releasing RegisterPreviewJob now forces the overlap.
	testutil.AwaitClosed(t, "Close passes preview snapshot and waits for in-flight preview", runtimeCloseEntered)

	select {
	case <-closeDone:
		t.Fatal("Close returned before overlapping preview registration drained")
	default:
	}

	close(releaseReg)

	testutil.AwaitClosed(t, "Close completes after overlapping preview stops", closeDone)
	testutil.AwaitClosed(t, "ExecuteTool returns after overlapping preview stops", execDone)

	testutil.FailErr(t, "svc.Close", closeErr)
	if !errors.Is(execErr, pythonruntime.ErrRuntimeClosed) {
		t.Fatalf("overlapping preview ExecuteTool error = %v, want ErrRuntimeClosed", execErr)
	}
	if reg.unregisteredCount() != 1 {
		t.Fatalf("expected 1 UnregisterPreviewJob call for stopped overlapping preview, got %d", reg.unregisteredCount())
	}
	if active := svc.ActivePreviewJobs(); len(active) != 0 {
		t.Fatalf("expected 0 active preview jobs after Close, got %+v", active)
	}
	if conn, err := net.Dial("tcp", rec.Address); err == nil {
		_ = conn.Close()
		t.Fatalf("overlapping preview listener %s remained reachable after Close", rec.Address)
	}
}

func TestServiceCloseWaitsForConcurrentStopPreviewJob(t *testing.T) {
	ctx := t.Context()

	unregEntered := make(chan struct{})
	unregRelease := make(chan struct{})
	runtimeCloseEntered := make(chan struct{})

	var svc *Service
	reg := &blockingPreviewRegistry{
		unregEntered: unregEntered,
		unregRelease: unregRelease,
		onUnregister: func() {
			// Prove previewMu is not held across PreviewListener.Stop.
			_ = svc.ActivePreviewJobs()
		},
	}
	rt := &stubRuntime{
		closeFn: func(_ context.Context) error {
			close(runtimeCloseEntered)
			return nil
		},
	}
	var scratchDir string
	svc, scratchDir = newLifecycleTestService(t, rt, nil, reg)

	resp, err := svc.ExecuteTool(ctx, ToolRequest{
		Mode:   pythonruntime.ModeModule,
		Module: "http.server",
		Args:   []string{"0"},
		Policy: func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "start preview listener", err)
	if resp == nil || resp.PreviewRecord == nil {
		t.Fatalf("expected PreviewRecord in ToolResponse, got %+v", resp)
	}
	jobID := resp.PreviewRecord.JobID
	boundAddr := resp.PreviewRecord.Address

	stopDone := make(chan struct{})
	var stopErr error
	go func() {
		defer close(stopDone)
		stopErr = svc.StopPreviewJob(ctx, jobID)
	}()

	// StopPreviewJob has deleted jobID under previewMu, unlocked, and is inside pl.Stop.
	testutil.AwaitClosed(t, "StopPreviewJob enters UnregisterPreviewJob", unregEntered)

	closeDone := make(chan struct{})
	var closeErr error
	go func() {
		defer close(closeDone)
		closeErr = svc.Close(ctx)
	}()

	testutil.AwaitClosed(t, "Close finishes Runtime.Close and waits on stoppingPreviews", runtimeCloseEntered)

	select {
	case <-closeDone:
		t.Fatal("Close returned while concurrent StopPreviewJob was still stopping preview")
	default:
	}
	if _, err := os.Stat(scratchDir); err != nil {
		t.Fatalf("ownedScratch removed before concurrent StopPreviewJob completed: %v", err)
	}

	close(unregRelease)

	testutil.AwaitClosed(t, "Close completes after StopPreviewJob finishes", closeDone)
	testutil.AwaitClosed(t, "StopPreviewJob finishes", stopDone)

	testutil.FailErr(t, "StopPreviewJob", stopErr)
	testutil.FailErr(t, "svc.Close", closeErr)
	if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ownedScratch still exists after Close: stat err=%v", err)
	}
	if active := svc.ActivePreviewJobs(); len(active) != 0 {
		t.Fatalf("expected 0 active preview jobs after Close, got %+v", active)
	}
	if conn, err := net.Dial("tcp", boundAddr); err == nil {
		_ = conn.Close()
		t.Fatalf("preview listener %s remained reachable after Close", boundAddr)
	}
}
