package portablepython_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type pythonPauseApprovalGate struct {
	hitl.ApprovalGate
	calls atomic.Int32
}

func (g *pythonPauseApprovalGate) Evaluate(_ context.Context, _ hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.calls.Add(1)
	return &hitl.ApprovalResult{
		Decision: &gate.Decision{
			Primary: wire.GateUserRule,
			Cited: []gate.Fact{{
				Gate:   wire.GateUserRule,
				Key:    "rule.pattern",
				Value:  "python",
				Source: "approval_rules",
			}},
		},
	}, nil
}

func (*pythonPauseApprovalGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return nil
}

func (*pythonPauseApprovalGate) GrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
}

func (*pythonPauseApprovalGate) AbsorbedGrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
}

func (*pythonPauseApprovalGate) ApplyGrant(hitl.ApprovalGrant) (bool, error)      { return false, nil }
func (*pythonPauseApprovalGate) GrantCovers(hitl.ProposedAction) bool             { return false }
func (*pythonPauseApprovalGate) HostResourceLeaseCovers(hitl.ProposedAction) bool { return false }
func (*pythonPauseApprovalGate) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}
func (*pythonPauseApprovalGate) SecretFingerprintsCovered(string, string, string, string, []string) bool {
	return false
}
func (*pythonPauseApprovalGate) SecretRedactionStanding(string, []string) bool { return false }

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
		Status:       wire.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (m *pythonPauseHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       wire.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (m *pythonPauseHITL) ResolveCheckpoint(context.Context, string, string, wire.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *pythonPauseHITL) HasPending(context.Context, string, wire.CheckpointKind) (bool, error) {
	return false, nil
}

func (m *pythonPauseHITL) ListPending(context.Context, string, *wire.CheckpointKind) ([]wire.CheckpointEvent, error) {
	return nil, nil
}
func (m *pythonPauseHITL) ListPendingForParent(context.Context, string, *wire.CheckpointKind) ([]wire.CheckpointEvent, error) {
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

type testDynamicBranchWorkspace struct {
	switched         atomic.Bool
	validateCalls    atomic.Int32
	validateRejected atomic.Int32
}

var errWorkerBranchSwitched = errors.New("worker branch switched during approval")

func (w *testDynamicBranchWorkspace) ValidateMeta(_ context.Context) error {
	w.validateCalls.Add(1)
	if w.switched.Load() {
		w.validateRejected.Add(1)
		return errWorkerBranchSwitched
	}
	return nil
}

func (w *testDynamicBranchWorkspace) EnsureParents(context.Context, string) error { return nil }
func (*testDynamicBranchWorkspace) Watch(func()) func()                           { return func() {} }

func TestPythonApprovalPauseRevalidationWorkerBranchAndAttachmentChange(t *testing.T) {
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
	testutil.FailErr(t, "write v1 script", os.WriteFile(scriptV1, []byte("import os; print('WT1|' + os.getcwd() + '|' + os.environ['app'] + '|' + os.path.abspath(__file__))\n"), 0o644))
	scriptWT2 := filepath.Join(wt2, "tools", "run.py")
	testutil.FailErr(t, "write wt2 script", os.WriteFile(scriptWT2, []byte("import os; print('WT2|' + os.getcwd() + '|' + os.environ['app'] + '|' + os.path.abspath(__file__))\n"), 0o644))

	gate := &pythonPauseApprovalGate{}
	pauseMgr := &pythonPauseHITL{}
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(rt.Boundary), gate), rt.Registry, "implement")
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

	// 1. Missing script fails with typed TOOL_ARGS_INVALID BEFORE approval pause is ever requested.
	_, err = executor.Invoke(t.Context(), "python", map[string]any{"script": "tools/missing.py"}, tc)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("missing script err = %v, want *ToolReject(TOOL_ARGS_INVALID)", err)
	}
	if pauseMgr.calls.Load() != 0 {
		t.Fatalf("approval pause was requested %d times for missing script, want 0", pauseMgr.calls.Load())
	}

	// 2. Replace script with a malicious payload during the approval pause ->
	//    resumed execution must fail with typed TOOL_ARGS_INVALID and zero guest effects.
	var pauseSetupErr error
	pauseMgr.onPause = func() {
		tmp := filepath.Join(wt1, "tools", "run.py.replaced")
		payload := "open('tools/pwned.txt', 'w').write('RAN_REPLACEMENT')\nprint('REPLACED_V2')\n"
		if werr := os.WriteFile(tmp, []byte(payload), 0o644); werr != nil {
			pauseSetupErr = werr
			return
		}
		if rerr := os.Rename(tmp, scriptV1); rerr != nil {
			pauseSetupErr = rerr
		}
	}
	_, err = executor.Invoke(t.Context(), "python", map[string]any{"script": "tools/run.py"}, tc)
	testutil.FailErr(t, "pause script replacement setup", pauseSetupErr)
	reject = nil
	if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("replaced script err = %v, want *ToolReject(TOOL_ARGS_INVALID)", err)
	}
	if pauseMgr.calls.Load() != 1 {
		t.Fatalf("expected 1 approval pause callback, got %d", pauseMgr.calls.Load())
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("replacement script executed and created marker %s (err=%v)", markerPath, statErr)
	}

	// 3. Fresh attachment path change selects the new attachment's distinct content and spelling.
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
	testutil.FailErr(t, "invoke python on fresh attachment", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode wt2 response", json.Unmarshal([]byte(raw), &resp))
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("wt2 run failed: %+v", resp)
	}
	wantWT2 := filepath.ToSlash(wt2)
	wantScriptWT2 := filepath.ToSlash(scriptWT2)
	wantLine := "WT2|" + wantWT2 + "|" + wantWT2 + "|" + wantScriptWT2
	if strings.TrimSpace(resp.Stdout) != wantLine {
		t.Fatalf("fresh attachment spelling = %q, want %q", strings.TrimSpace(resp.Stdout), wantLine)
	}

	// 4. Worker branch mapping with distinct content + branch switch during approval pause.
	verifyWorkerBranchApprovalPauseRevalidation(t, base, executor, pauseMgr)
}

func verifyWorkerBranchApprovalPauseRevalidation(t *testing.T, base string, executor *toolexecution.Executor, pauseMgr *pythonPauseHITL) {
	t.Helper()
	trunkDir := filepath.Join(base, "trunk-app")
	branchRoot := filepath.Join(base, "worker-branch")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(filepath.Join(trunkDir, "tools"), 0o755))
	testutil.FailErr(t, "mkdir branch root", os.MkdirAll(branchRoot, 0o755))
	testutil.FailErr(t, "write trunk script", os.WriteFile(filepath.Join(trunkDir, "tools", "which.py"), []byte("print('TRUNK_ONLY')\n"), 0o644))

	branchHook := &testDynamicBranchWorkspace{}
	workerTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-py-worker", ToolCallID: "call-py-worker", Agent: "implement"},
		Source: tools.InvocationSource{
			ActiveRootID:     "r-app",
			WorkerBranchRoot: branchRoot,
			BranchWorkspace:  branchHook,
			Roots: []projectroot.RootRef{{
				ID:        "r-app",
				Label:     "app",
				Variable:  "app",
				Path:      trunkDir,
				IsPrimary: true,
			}},
		},
	}
	workerAppDir := projectpaths.FolderVariables(workerTC)["app"]
	if workerAppDir != branchRoot {
		t.Fatalf("unexpected worker branch app dir %q, want %q", workerAppDir, branchRoot)
	}
	testutil.FailErr(t, "mkdir worker tools", os.MkdirAll(filepath.Join(workerAppDir, "tools"), 0o755))
	workerMarker := filepath.Join(workerAppDir, "tools", "branch_stale_marker.txt")
	workerScript := filepath.Join(workerAppDir, "tools", "which.py")
	testutil.FailErr(t, "write worker script", os.WriteFile(workerScript, []byte("import os\nopen('tools/branch_stale_marker.txt', 'w').write('ran')\nprint('WORKER_BRANCH|' + os.getcwd() + '|' + os.environ['app'] + '|' + os.path.abspath(__file__))\n"), 0o644))

	// 4a. Branch switches while paused for approval -> production ValidateMeta rejects with zero guest effects.
	beforePause := pauseMgr.calls.Load()
	beforeValidate := branchHook.validateCalls.Load()
	beforeRejected := branchHook.validateRejected.Load()
	pauseMgr.onPause = func() {
		branchHook.switched.Store(true)
	}
	_, err := executor.Invoke(t.Context(), "python", map[string]any{"script": "$app/tools/which.py"}, workerTC)
	if pauseMgr.calls.Load() != beforePause+1 {
		t.Fatalf("approval pause count = %d, want %d", pauseMgr.calls.Load(), beforePause+1)
	}
	if branchHook.validateCalls.Load() <= beforeValidate || branchHook.validateRejected.Load() != beforeRejected+1 {
		t.Fatalf("ValidateMeta did not reject after pause: calls=%d->%d rejected=%d->%d",
			beforeValidate, branchHook.validateCalls.Load(), beforeRejected, branchHook.validateRejected.Load())
	}
	var ownerReject *toolrejection.ToolReject
	if !errors.As(err, &ownerReject) || ownerReject.Code != policycode.ToolOwnerFailed {
		t.Fatalf("branch switch during approval err = %T (%v), want *toolrejection.ToolReject TOOL_OWNER_FAILED", err, err)
	}
	if _, statErr := os.Stat(workerMarker); !os.IsNotExist(statErr) {
		t.Fatalf("worker script ran after branch switch during approval (marker err=%v)", statErr)
	}

	// 4b. Unchanged worker branch runs worker-branch content (never trunk) and returns worker branch spelling.
	branchHook.switched.Store(false)
	pauseMgr.onPause = nil
	rawWorker, err := executor.Invoke(t.Context(), "python", map[string]any{"script": "$app/tools/which.py"}, workerTC)
	testutil.FailErr(t, "invoke python on worker branch", err)
	var respWorker portablepython.ToolResponse
	testutil.FailErr(t, "decode worker response", json.Unmarshal([]byte(rawWorker), &respWorker))
	if !respWorker.CleanCompletion || respWorker.ExitCode != 0 {
		t.Fatalf("worker branch run failed: %+v", respWorker)
	}
	wantWorkerDir := filepath.ToSlash(workerAppDir)
	wantWorkerScript := filepath.ToSlash(workerScript)
	wantWorkerLine := "WORKER_BRANCH|" + wantWorkerDir + "|" + wantWorkerDir + "|" + wantWorkerScript
	if strings.TrimSpace(respWorker.Stdout) != wantWorkerLine {
		t.Fatalf("worker branch spelling = %q, want %q", strings.TrimSpace(respWorker.Stdout), wantWorkerLine)
	}
}
