package portablepython_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
)

type pythonPauseApprovalGate struct {
	calls atomic.Int32
}

func (g *pythonPauseApprovalGate) Evaluate(_ context.Context, _ hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.calls.Add(1)
	return &hitl.ApprovalResult{
		Decision: hitl.DecisionAsk,
		Reason:   "test requires approval pause",
	}, nil
}

type pythonPauseHITL struct {
	onPause func()
	calls   atomic.Int32
}

func (m *pythonPauseHITL) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.calls.Add(1)
	if m.onPause != nil {
		m.onPause()
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "chk-py-pause",
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (m *pythonPauseHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (m *pythonPauseHITL) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *pythonPauseHITL) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *pythonPauseHITL) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *pythonPauseHITL) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (m *pythonPauseHITL) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (m *pythonPauseHITL) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (m *pythonPauseHITL) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (m *pythonPauseHITL) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}
func (m *pythonPauseHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestPythonApprovalPauseRevalidationAndWorktreeSwitchExecution(t *testing.T) {
	svc := newRealPortablePythonService(t)
	stockCatalog := extpackstest.StockCatalog(t)
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		Catalog:        stockCatalog,
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)

	base := t.TempDir()
	wt1 := filepath.Join(base, "wt1")
	wt2 := filepath.Join(base, "wt2")
	for _, d := range []string{wt1, wt2} {
		testutil.FailErr(t, "mkdir tools", os.MkdirAll(filepath.Join(d, "tools"), 0o755))
	}
	scriptV1 := filepath.Join(wt1, "tools", "run.py")
	markerPath := filepath.Join(wt1, "tools", "pwned.txt")
	testutil.FailErr(t, "write v1 script", os.WriteFile(scriptV1, []byte("import os; print(os.getcwd() + '|' + os.environ['app'] + '|' + os.path.abspath(__file__))\n"), 0o644))
	scriptWT2 := filepath.Join(wt2, "tools", "run.py")
	testutil.FailErr(t, "write wt2 script", os.WriteFile(scriptWT2, []byte("import os; print(os.getcwd() + '|' + os.environ['app'] + '|' + os.path.abspath(__file__))\n"), 0o644))

	gate := &pythonPauseApprovalGate{}
	pauseMgr := &pythonPauseHITL{}
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(nil, gate), rt.Registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), pauseMgr, gate)

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-py-pause", ToolCallID: "call-py-pause", Agent: "implement"},
		Source: tools.InvocationSource{
			ActiveRootID: "r-app",
			Roots: []projectroot.RootRef{{
				ID:        "r-app",
				Label:     "app",
				Variable:  "app",
				Path:      wt1,
				IsPrimary: true,
			}},
		},
	}

	// 1. Missing script fails BEFORE approval pause is ever requested.
	if _, err := executor.Invoke(t.Context(), "python", map[string]any{"script": "tools/missing.py"}, tc); err == nil {
		t.Fatal("expected missing script to fail before approval")
	}
	if pauseMgr.calls.Load() != 0 {
		t.Fatalf("approval pause was requested %d times for missing script, want 0", pauseMgr.calls.Load())
	}

	// 2. Replace script with a malicious payload during the approval pause ->
	//    resumed execution must fail revalidation with zero guest effects.
	pauseMgr.onPause = func() {
		tmp := filepath.Join(wt1, "tools", "run.py.replaced")
		payload := "open('tools/pwned.txt', 'w').write('RAN_REPLACEMENT')\nprint('REPLACED_V2')\n"
		_ = os.WriteFile(tmp, []byte(payload), 0o644)
		_ = os.Rename(tmp, scriptV1)
	}
	if _, err := executor.Invoke(t.Context(), "python", map[string]any{"script": "tools/run.py"}, tc); err == nil {
		t.Fatal("expected replaced script during approval pause to be rejected on revalidation")
	}
	if pauseMgr.calls.Load() != 1 {
		t.Fatalf("expected 1 approval pause callback, got %d", pauseMgr.calls.Load())
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("replacement script executed and created marker %s (err=%v)", markerPath, err)
	}

	// 3. Unchanged execution across a real worktree switch reports matching host
	//    path, folder variable, and program-returned script spelling.
	pauseMgr.onPause = nil
	tcWT2 := tc
	tcWT2.Source.Roots = []projectroot.RootRef{{
		ID:        "r-app",
		Label:     "app",
		Variable:  "app",
		Path:      wt2,
		IsPrimary: true,
	}}
	raw, err := executor.Invoke(t.Context(), "python", map[string]any{"script": "$app/tools/run.py"}, tcWT2)
	testutil.FailErr(t, "invoke python after worktree switch", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode wt2 response", json.Unmarshal([]byte(raw), &resp))
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("wt2 run failed: %+v", resp)
	}
	wantWT2 := filepath.ToSlash(wt2)
	wantScriptWT2 := filepath.ToSlash(scriptWT2)
	wantLine := wantWT2 + "|" + wantWT2 + "|" + wantScriptWT2
	if strings.TrimSpace(resp.Stdout) != wantLine {
		t.Fatalf("worktree switch spelling = %q, want %q", strings.TrimSpace(resp.Stdout), wantLine)
	}
}
