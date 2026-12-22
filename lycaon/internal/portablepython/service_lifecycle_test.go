package portablepython

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type pausedReceiptStore struct {
	captureReceiptStore
	started chan struct{}
	resume  chan struct{}
}

func (s *pausedReceiptStore) SavePythonReceipt(ctx context.Context, receipt pythonevidence.PythonReceipt) error {
	close(s.started)
	<-s.resume
	return s.captureReceiptStore.SavePythonReceipt(ctx, receipt)
}

func TestServiceShutdownDrainsFinalization(t *testing.T) {
	started := make(chan struct{})
	rt := &fakeRuntime{onExecute: func(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
		close(started)
		<-ctx.Done()
		return &pythonruntime.ExecutionResult{ExecutionID: inv.ExecutionID, ExitCode: 1, Stop: &pythonruntime.TerminalStop{Code: policycode.PythonCancelled}}, nil
	}}
	store := &pausedReceiptStore{started: make(chan struct{}), resume: make(chan struct{})}
	s := newFakeService(rt, pythonruntime.NewSystemClock(), store)
	s.ownedScratch = t.TempDir()
	req := ToolRequest{SessionID: "session", Actor: "coordinator", View: "project", Mode: pythonruntime.ModeCode, Code: "pass"}
	ctx := t.Context()
	finished := make(chan error, 1)
	go func() {
		_, err := s.ExecuteTool(ctx, req)
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("execution did not start: %v", err)
	}
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- s.Close(ctx) }()
	}
	select {
	case <-store.started:
	case err := <-finished:
		t.Fatalf("missing receipt: %v", err)
	}
	_, lateErr := s.ExecuteTool(ctx, req)
	_, scratchErr := os.Stat(s.ownedScratch)
	close(store.resume)
	testutil.FailErr(t, "scratch during finalization", scratchErr)
	if !errors.Is(lateErr, pythonruntime.ErrRuntimeClosed) {
		t.Fatalf("late admission: %v", lateErr)
	}
	testutil.FailErr(t, "cancel invocation", <-finished)
	for range 2 {
		testutil.FailErr(t, "close service", <-closed)
	}
	if _, err := os.Stat(s.ownedScratch); !errors.Is(err, os.ErrNotExist) || len(store.saved) != 1 || rt.calls.Load() != 1 {
		t.Fatalf("scratch=%v receipts=%d invocations=%d", err, len(store.saved), rt.calls.Load())
	}
}
