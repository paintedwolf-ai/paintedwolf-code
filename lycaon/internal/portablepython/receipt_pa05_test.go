package portablepython

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stepClock struct {
	now time.Time
}

func (c *stepClock) Now() time.Time { return c.now }

func (c *stepClock) MonotonicNanos() int64 { return c.now.UnixNano() }

func (*stepClock) WallResolutionNanos() int64 { return 1 }

func (*stepClock) MonotonicResolutionNanos() int64 { return 1 }

func (c *stepClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

type fakeRuntime struct {
	onClose   func(context.Context) error
	calls     atomic.Int32
	onExecute func(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error)
}

func (f *fakeRuntime) Execute(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	f.calls.Add(1)
	if f.onExecute == nil {
		return &pythonruntime.ExecutionResult{ExecutionID: inv.ExecutionID, Backend: pythonruntime.BackendWazeroInterpreter, CleanCompletion: true}, nil
	}
	return f.onExecute(ctx, inv)
}

func (*fakeRuntime) Info() pythonruntime.RuntimeInfo { return pythonruntime.RuntimeInfo{} }
func (*fakeRuntime) Manifest() *pythonruntime.ImageManifest {
	return &pythonruntime.ImageManifest{ImageID: "test-img"}
}
func (*fakeRuntime) ImportAudit() *pythonruntime.ImportAuditReport { return nil }
func (f *fakeRuntime) Close(ctx context.Context) error {
	if f.onClose != nil {
		return f.onClose(ctx)
	}
	return nil
}

type captureReceiptStore struct {
	saved    []pythonevidence.PythonReceipt
	saveErr  error
	saveHits atomic.Int32
}

func (s *captureReceiptStore) SavePythonReceipt(_ context.Context, receipt pythonevidence.PythonReceipt) error {
	s.saveHits.Add(1)
	if s.saveErr != nil {
		return s.saveErr
	}
	s.saved = append(s.saved, receipt)
	return nil
}

func (s *captureReceiptStore) LoadPythonReceipt(_ context.Context, executionID string) (pythonevidence.PythonReceipt, string, error) {
	for _, rec := range s.saved {
		if rec.ExecutionID == executionID {
			_, rev, err := pythonevidence.MarshalReceipt(rec)
			return rec, rev, err
		}
	}
	return pythonevidence.PythonReceipt{}, "", pythonevidence.ErrReceiptNotFound
}

func newFakeService(rt pythonruntime.Runtime, clk pythonruntime.Clock, store pythonevidence.ReceiptStore) *Service {
	return &Service{
		runtime:         rt,
		runtimeManifest: &pythonruntime.ImageManifest{ImageID: "test-image"},
		clock:           clk,
		screener:        pythonevidence.TestSecretScreener{},
		receiptStore:    store,
		inlineBudget:    DefaultInlineBudgetBytes,
	}
}

func TestExecuteToolUsesPlainUUIDAndRecordsGuestStartTime(t *testing.T) {
	startTime := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	clk := &stepClock{now: startTime}
	rt := &fakeRuntime{
		onExecute: func(_ context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
			// Advance clock while the guest is running.
			clk.Advance(7 * time.Second)
			_, _ = inv.Stdout.Write([]byte("ok\n"))
			return &pythonruntime.ExecutionResult{
				ExecutionID:     inv.ExecutionID,
				ExitCode:        0,
				CleanCompletion: true,
			}, nil
		},
	}
	store := &captureReceiptStore{}
	svc := newFakeService(rt, clk, store)

	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		Caller: Caller{
			SessionID: uuid.NewString(),
			Actor:     "coordinator",
			View:      "project",
		},
		Mode: pythonruntime.ModeCode,
		Code: "print('ok')",
	})
	testutil.FailErr(t, "execute tool", err)

	if strings.HasPrefix(resp.ExecutionID, "py-exec-") {
		t.Fatalf("new execution ID must be a plain UUID, got %q", resp.ExecutionID)
	}
	if _, err := uuid.Parse(resp.ExecutionID); err != nil {
		t.Fatalf("execution ID %q is not a valid UUID: %v", resp.ExecutionID, err)
	}
	if resp.ReceiptID != resp.ExecutionID {
		t.Fatalf("ReceiptID = %q, want %q", resp.ReceiptID, resp.ExecutionID)
	}
	if len(store.saved) != 1 {
		t.Fatalf("saved receipts = %d, want 1", len(store.saved))
	}
	saved := store.saved[0]
	if !saved.StartedAt.Equal(startTime) {
		t.Fatalf("StartedAt = %v, want guest start time %v", saved.StartedAt, startTime)
	}
	if !saved.CompletedAt.Equal(startTime.Add(7 * time.Second)) {
		t.Fatalf("CompletedAt = %v, want %v", saved.CompletedAt, startTime.Add(7*time.Second))
	}
}

func TestExecuteToolA22ReceiptStoreFailureLeavesOutcomeUnchangedAndRunsOnce(t *testing.T) {
	clk := &stepClock{now: time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)}
	rt := &fakeRuntime{
		onExecute: func(_ context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
			clk.Advance(time.Second)
			_, _ = inv.Stdout.Write([]byte("script-output\n"))
			return &pythonruntime.ExecutionResult{
				ExecutionID:     inv.ExecutionID,
				ExitCode:        0,
				CleanCompletion: true,
			}, nil
		},
	}
	store := &captureReceiptStore{saveErr: errors.New("sqlite write failed")}
	svc := newFakeService(rt, clk, store)

	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		Caller: Caller{
			SessionID: uuid.NewString(),
			Actor:     "coordinator",
			View:      "project",
		},
		Mode: pythonruntime.ModeCode,
		Code: "print('script-output')",
	})
	testutil.FailErr(t, "execute tool when receipt store fails", err)

	if rt.calls.Load() != 1 {
		t.Fatalf("runtime executed %d times, want 1", rt.calls.Load())
	}
	if store.saveHits.Load() != 1 {
		t.Fatalf("save attempted %d times, want 1", store.saveHits.Load())
	}
	if resp.ExitCode != 0 || !resp.CleanCompletion || resp.Stdout != "script-output\n" {
		t.Fatalf("outcome changed on receipt failure: exit=%d clean=%v stdout=%q", resp.ExitCode, resp.CleanCompletion, resp.Stdout)
	}
	if resp.ReceiptID != "" {
		t.Fatalf("ReceiptID = %q, want empty when storing failed", resp.ReceiptID)
	}
	// Verify the resulting ActionDescriptor has no Receipt link.
	zero := 0
	card := actioncard.ForResult(actioncard.ResultInput{Result: api.ToolResult{
		Tool:            "python",
		ToolArgs:        map[string]any{"code": "print('script-output')"},
		CardFacts:       []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
		PythonReceiptID: resp.ReceiptID,
	}})
	if card == nil {
		t.Fatal("expected action card for settled python result")
	}
	for _, link := range card.Links {
		if link.Kind == "receipt" {
			t.Fatalf("unexpected receipt link when storing failed: %+v", link)
		}
	}
}
