package toolhost

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonManagedHTTPStopFacts(t *testing.T) {
	hops := httpevidence.RedirectHops{{Status: 307, URL: "https://example.org/start", Location: "https://example.org/next"}}
	wantHops := []any{map[string]any{"status": 307, "url": "https://example.org/start", "location": "https://example.org/next"}}
	refs := []string{"{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"}
	for _, tc := range []struct {
		name string
		stop pythonruntime.TerminalStop
		want map[string]any
	}{
		{"protected redirect", pythonruntime.TerminalStop{Code: "HTTP_REQUEST_FAILED", Redirects: hops, RedirectSecretReferences: refs}, map[string]any{"redirects": wantHops, "redirect_secret_references": refs}},
		{"outside slot", pythonruntime.TerminalStop{Code: toolrejection.SecretReferenceOutsideSinkCode, SecretRequestPosition: "json_key"}, map[string]any{"secret_request_position": "json_key"}},
		{"unrelated stop", pythonruntime.TerminalStop{Code: pythonruntime.StopRevisionConflict}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: &tc.stop}, tools.ToolContext{})
			if reject.Code != string(tc.stop.Code) || reject.Data["python_guest"] != true {
				t.Fatal("terminal refusal lost its code or Python provenance")
			}
			for _, key := range []string{"redirects", "redirect_secret_references", "secret_request_position"} {
				want, expected := tc.want[key]
				got, present := reject.Data[key]
				if present != expected || !reflect.DeepEqual(got, want) {
					t.Errorf("incorrect command Python refusal field %s", key)
				}
			}
		})
	}
}

func TestWorkerHTTPFailureMatchesPythonOwner(t *testing.T) {
	evidence := pythonadmission.NewMemoryEvidenceStore()
	evidence.RecordAdmission(pythonadmission.AdmissionRecord{OperationID: "request-1", Family: pythonruntime.EffectHTTP, Operation: "http.request"})
	response := &portablepython.ToolResponse{
		ExecutionID: "worker-execution", Backend: pythonruntime.BackendNativeAOT, ExitCode: 1, AdmissionEvidence: evidence,
		Stop: &pythonruntime.TerminalStop{OperationID: "request-1", Code: "HTTP_REQUEST_FAILED", Reason: "response ended before completion"},
	}
	got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, response).StopReject
	if !reflect.DeepEqual(got, pyhttpfixture.WorkerHTTPFailure()) {
		t.Fatalf("worker render fixture differs from bundled Python terminal observation: %+v", got)
	}
}

type captureRejectHITL struct {
	mu       sync.Mutex
	requests []hitl.CheckpointRequest
}

func (m *captureRejectHITL) RequestCheckpoint(_ context.Context, request hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, request)
	id := fmt.Sprintf("chk-preview-stop-%d", len(m.requests))
	m.mu.Unlock()
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusRejected,
	}, nil
}

func (m *captureRejectHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: hitl.DecisionStatusRejected}, nil
}

func (m *captureRejectHITL) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *captureRejectHITL) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *captureRejectHITL) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *captureRejectHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}
func (m *captureRejectHITL) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (m *captureRejectHITL) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (m *captureRejectHITL) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (m *captureRejectHITL) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (m *captureRejectHITL) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (m *captureRejectHITL) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *captureRejectHITL) requestAt(index int) hitl.CheckpointRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[index]
}

func invokeCommandStopExpectingFreshApproval(
	t *testing.T,
	rt *Runtime,
	mgr *captureRejectHITL,
	sessionID, handle string,
) string {
	t.Helper()
	before := mgr.count()
	_, err := rt.Executor.Invoke(t.Context(), "command_stop", map[string]any{"handle": handle}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: sessionID,
			Agent:     toolcontract.CoordinatorProfileID,
		},
	})
	if err == nil {
		t.Fatalf("command_stop(%s, %s) unexpectedly bypassed approval", sessionID, handle)
	}
	after := mgr.count()
	if after != before+1 {
		t.Fatalf("command_stop(%s, %s) raised %d checkpoints (err=%v), want 1 fresh checkpoint", sessionID, handle, after-before, err)
	}
	req := mgr.requestAt(before)
	if req.ProposedAction == nil {
		t.Fatalf("command_stop(%s, %s) raised checkpoint without ProposedAction", sessionID, handle)
	}
	if req.ProposedAction.Scope.SessionID != sessionID {
		t.Fatalf("checkpoint session = %q, want %q", req.ProposedAction.Scope.SessionID, sessionID)
	}
	if gotHandle, _ := req.ProposedAction.Invocation.Args["handle"].(string); gotHandle != handle {
		t.Fatalf("checkpoint handle = %q, want %q", gotHandle, handle)
	}
	return req.ProposedAction.Presentation.Command
}

func newCommandStopApprovalRuntime(t *testing.T, svc *portablepython.Service) (*Runtime, *captureRejectHITL) {
	t.Helper()
	approvalPath := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write approval rules", os.WriteFile(approvalPath, []byte("rules:\n  - category: tool\n    pattern: command_stop\n    effect: ask\n"), 0o600))
	store, err := settings.NewApprovalStoreAt(approvalPath)
	testutil.FailErr(t, "open approval store", err)

	rt, err := NewRuntime(RuntimeConfig{
		ConfigRoot:     configlayout.FindModuleRoot(),
		Catalog:        extpackstest.StockCatalog(t),
		Approvals:      store,
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)
	mgr := &captureRejectHITL{}
	rt.Authority.SetCheckpointManager(t.Context(), mgr)
	return rt, mgr
}

func TestCommandStopApprovalResolvesOrdinaryBackgroundCommand(t *testing.T) {
	rt, mgr := newCommandStopApprovalRuntime(t, nil)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	rt.Commands.SetBackgroundRegistry(bg)

	bgHandle, err := bg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   "sess-owner",
		CommandLine: "npm run dev",
		OriginTool:  "command",
		Run: func(runCtx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-runCtx.Done()
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start ordinary background program", err)
	t.Cleanup(func() { _, _ = bg.Lifecycle.Stop("sess-owner", bgHandle, bgprocess.TerminationStoppedByAgent) })

	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-owner", bgHandle); got != "npm run dev" {
		t.Fatalf("ordinary background approval command = %q, want %q", got, "npm run dev")
	}
	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-other", bgHandle); got != "" {
		t.Fatalf("unrelated session leaked ordinary background command = %q, want empty", got)
	}
}

func TestCommandStopApprovalResolvesLivePythonPreviewViaPortablePythonService(t *testing.T) {
	ctx := t.Context()
	requireNative := os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1"
	imageDir, discoverErr := portablepython.DiscoverImageDir()
	if discoverErr != nil {
		if requireNative {
			t.Fatalf("PW_REQUIRE_NATIVE_QUAL=1 requires staged Portable Python image: %v", discoverErr)
		}
		t.Skipf("staged Portable Python image not found: %v", discoverErr)
	}
	cfg := portablepython.ServiceConfig{
		ImageDir:    imageDir,
		ScratchRoot: t.TempDir(),
	}
	if requireNative {
		cfg.Backend = pythonruntime.BackendNativeAOT
	} else if strings.TrimSpace(os.Getenv(pythonruntime.EnvEngineDir)) == "" && strings.TrimSpace(os.Getenv("LYCAON_ENGINE_ROOT")) == "" {
		cfg.Backend = pythonruntime.BackendWazeroCompiler
	}
	svc, err := portablepython.NewService(ctx, cfg)
	testutil.FailErr(t, "open portable Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(context.Background())) })
	if requireNative && svc.RuntimeInfo().Backend != pythonruntime.BackendNativeAOT {
		t.Fatalf("PW_REQUIRE_NATIVE_QUAL=1 backend = %q, want %q", svc.RuntimeInfo().Backend, pythonruntime.BackendNativeAOT)
	}

	rt, mgr := newCommandStopApprovalRuntime(t, svc)

	previewDir := t.TempDir()
	testutil.FailErr(t, "seed preview index", os.WriteFile(filepath.Join(previewDir, "index.html"), []byte("<h1>ok</h1>"), 0o600))
	resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		Mode:      pythonruntime.ModeModule,
		Module:    "http.server",
		Args:      []string{"--bind", "127.0.0.1", "0"},
		SessionID: "sess-owner",
		CallID:    "call-preview-approval",
		Roots:     []pythondocuments.HostRootConfig{{ID: "ws", Dir: previewDir}},
		Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "start preview via PortablePython service", err)
	if resp == nil || resp.Preview == nil || !resp.Preview.Active() {
		t.Fatalf("expected active preview from PortablePython service, got %+v", resp)
	}
	rec := resp.Preview.Record()
	t.Cleanup(func() { _ = svc.StopPreviewJobForSession(context.Background(), "sess-owner", rec.JobID) })
	wantPreviewCmd := fmt.Sprintf("python3 -m http.server --bind 127.0.0.1 %d (%s)", rec.Port, rec.Directory)

	// 1. Before SetBackgroundRegistry is called, runtime init wiring resolves the live preview and isolates sessions.
	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-owner", rec.JobID); got != wantPreviewCmd {
		t.Fatalf("pre-bgRegistry owner approval command = %q, want %q", got, wantPreviewCmd)
	}
	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-other", rec.JobID); got != "" {
		t.Fatalf("pre-bgRegistry unrelated session leaked preview command = %q, want empty", got)
	}

	// 2. After attaching real bgprocess.Registry, both preview and ordinary background handles resolve accurately without cross-session leakage.
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	rt.Commands.SetBackgroundRegistry(bg)
	bgHandle, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID:   "sess-owner",
		CommandLine: "npm run dev",
		OriginTool:  "command",
		Run: func(runCtx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-runCtx.Done()
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start ordinary background program", err)
	t.Cleanup(func() { _, _ = bg.Lifecycle.Stop("sess-owner", bgHandle, bgprocess.TerminationStoppedByAgent) })

	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-owner", rec.JobID); got != wantPreviewCmd {
		t.Fatalf("post-bgRegistry owner preview approval command = %q, want %q", got, wantPreviewCmd)
	}
	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-other", rec.JobID); got != "" {
		t.Fatalf("post-bgRegistry unrelated session leaked preview command = %q, want empty", got)
	}
	if got := invokeCommandStopExpectingFreshApproval(t, rt, mgr, "sess-owner", bgHandle); got != "npm run dev" {
		t.Fatalf("ordinary background approval command = %q, want %q", got, "npm run dev")
	}
}
