package pycommandfixture_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingBundledPythonRunner struct {
	lastReq command.PythonExecutionRequest
	calls   int
}

func (r *recordingBundledPythonRunner) ExecuteCommand(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	r.calls++
	r.lastReq = req
	execID := "py-exec-fixture-" + req.ToolCtx.Identity.ToolCallID
	receiptID := "py-receipt-fixture-" + req.ToolCtx.Identity.ToolCallID
	if req.ToolCtx.Effects.Out != nil {
		req.ToolCtx.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
			o.Facts = o.Facts.WithPythonStageRuntimes(guidance.PythonStageRuntimeFact{
				Command:          req.CommandName,
				InitiatingTool:   req.InitiatingTool,
				ProgramID:        req.ProgramID,
				StageExecutionID: req.StageExecutionID,
				RuntimeKind:      "bundled",
				ExecutionID:      execID,
				ReceiptID:        receiptID,
				CleanCompletion:  true,
			})
		})
	}
	return command.PythonExecutionResponse{
		ExitCode:       0,
		Stdout:         "fixture-python-ok:" + req.ToolCtx.Identity.ToolCallID + "\n",
		ExecutionID:    execID,
		ReceiptID:      receiptID,
		Backend:        "wasm",
		EngineTag:      "fixture",
		RuntimeImageID: "fixture-image",
	}, nil
}

func findRecordedInvocationID(t *testing.T, receipts []api.InvocationReceipt, toolCallID string) string {
	t.Helper()
	for _, r := range receipts {
		if r.ToolCallID == toolCallID && r.Tool == "command" {
			return r.ID
		}
	}
	t.Fatalf("no recorded command receipt found for tool_call_id=%q in %+v", toolCallID, receipts)
	return ""
}

func TestBindRunAndRunCodeThroughRegisteredCommand(t *testing.T) {
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		Catalog: extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "construct toolhost runtime", err)

	const sessionID = "sess-pycommandfixture"
	fixture := pycommandfixture.Bind(t, rt.Commands, sessionID)
	if fixture == nil || fixture.Recorder == nil || fixture.Runtime == nil {
		t.Fatalf("Bind returned incomplete fixture: %+v", fixture)
	}

	// 1. Exercise the real toolhost rt.Registry populated by Bind (not bypassed by a custom handler).
	boundTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:  testdbseed.DefaultProjectID,
			SessionID:  sessionID,
			Agent:      toolcontract.CoordinatorProfileID,
			ToolCallID: "call-bound-host",
		},
		Source: tools.InvocationSource{
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "root", Path: fixture.Dir, IsPrimary: true}},
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        "orchestrate_plan",
			TurnOfferedToolNames: []string{"command"},
		},
	}
	boundRaw, err := pycommandfixture.Run(t, t.Context(), rt.Registry, fixture.Recorder, `echo bound-host-ok`, boundTC)
	testutil.FailErr(t, "run native command through bound rt.Registry", err)
	var boundOut command.ProgramOutcome
	testutil.FailErr(t, "decode bound rt.Registry outcome", json.Unmarshal([]byte(boundRaw), &boundOut))
	if boundOut.State != "completed" || boundOut.Status != 0 || boundOut.Stdout != "bound-host-ok\n" || boundOut.ProgramID == "" {
		t.Fatalf("bound rt.Registry outcome = %+v, want completed status 0 stdout bound-host-ok", boundOut)
	}
	receipts, err := fixture.Recorder.ListSession(t.Context(), sessionID)
	testutil.FailErr(t, "list session receipts after bound host run", err)
	boundReceiptID := findRecordedInvocationID(t, receipts, "call-bound-host")
	if boundReceiptID == "" {
		t.Fatal("bound host receipt ID is empty")
	}

	// 2. Exercise RunCode and direct Run with an isolated recording Python runner and verify
	// exact receipt linkage, stage/execution identity correspondence, and directory setup.
	runner := &recordingBundledPythonRunner{}
	fixture.Runtime.PortablePython = runner
	var capturedCommandInvocationID string
	testutil.FailErr(t, "register command entry", fixture.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		capturedCommandInvocationID = tc.Invocation.ID
		return fixture.Runtime.Run(ctx, "command", args, tc)
	}))

	baseTC := func(callID string) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:  testdbseed.DefaultProjectID,
				SessionID:  sessionID,
				Agent:      "fixture",
				ToolCallID: callID,
			},
			Source: tools.InvocationSource{
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "root", Path: fixture.Dir, IsPrimary: true}},
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"command"},
			},
		}
	}

	tc := baseTC("call-runcode-defaults")
	out := pycommandfixture.RunCode(t, fixture.Runtime.Registry, fixture.Recorder, `print("hello from fixture")`, tc)
	if out.State != "completed" || out.Status != 0 {
		t.Fatalf("RunCode outcome = %+v, want completed status 0", out)
	}
	if !strings.Contains(out.Stdout, "fixture-python-ok:call-runcode-defaults") {
		t.Fatalf("RunCode stdout = %q, want call-runcode-defaults marker", out.Stdout)
	}
	if runner.calls != 1 {
		t.Fatalf("runner calls = %d, want 1", runner.calls)
	}

	receipts, err = fixture.Recorder.ListSession(t.Context(), sessionID)
	testutil.FailErr(t, "list session receipts after RunCode", err)
	runCodeReceiptID := findRecordedInvocationID(t, receipts, "call-runcode-defaults")
	if capturedCommandInvocationID != runCodeReceiptID {
		t.Fatalf("command handler invocation ID = %q, want recorded receipt ID %q", capturedCommandInvocationID, runCodeReceiptID)
	}
	if runner.lastReq.ToolCtx.Invocation.ID != runner.lastReq.StageExecutionID {
		t.Fatalf("stage runner invocation ID = %q, want StageExecutionID %q", runner.lastReq.ToolCtx.Invocation.ID, runner.lastReq.StageExecutionID)
	}
	if runner.lastReq.ToolCtx.Host.SessionOutputDir == "" || runner.lastReq.ToolCtx.Host.SessionScratchDir == "" {
		t.Fatalf("default session directories were not populated: output=%q scratch=%q", runner.lastReq.ToolCtx.Host.SessionOutputDir, runner.lastReq.ToolCtx.Host.SessionScratchDir)
	}
	if _, statErr := os.Stat(enginepaths.ProgramTempUnder(runner.lastReq.ToolCtx.Host.SessionScratchDir)); statErr != nil {
		t.Fatalf("program temp dir under scratch not created: %v", statErr)
	}
	if runner.lastReq.ToolCtx.Effects.Out == nil {
		t.Fatal("default Effects.Out was not initialized")
	}

	stage := out.PythonRuntimes[0]
	if stage.ProgramID != runner.lastReq.ProgramID || stage.ProgramID != out.ProgramID {
		t.Fatalf("ProgramID mismatch: stage=%q req=%q outcome=%q", stage.ProgramID, runner.lastReq.ProgramID, out.ProgramID)
	}
	if stage.StageExecutionID != runner.lastReq.StageExecutionID {
		t.Fatalf("StageExecutionID = %q, want captured request %q", stage.StageExecutionID, runner.lastReq.StageExecutionID)
	}
	if stage.ExecutionID != "py-exec-fixture-call-runcode-defaults" || stage.ReceiptID != "py-receipt-fixture-call-runcode-defaults" {
		t.Fatalf("execution/receipt ID mismatch: %+v", stage)
	}

	// 3. Explicit directories and direct Run invocation preserve caller paths, complete, and make a second call.
	tcExplicit := baseTC("call-run-explicit")
	tcExplicit.Host.SessionOutputDir = fixture.OutputDir
	tcExplicit.Host.SessionScratchDir = fixture.ScratchDir
	tcExplicit.Effects.Out = &tools.ToolInvocationOut{}

	raw, err := pycommandfixture.Run(t, t.Context(), fixture.Runtime.Registry, fixture.Recorder, `python3 -c 'print(1)'`, tcExplicit)
	testutil.FailErr(t, "direct Run", err)
	if runner.calls != 2 {
		t.Fatalf("runner calls after direct Run = %d, want 2", runner.calls)
	}
	var directOut command.ProgramOutcome
	testutil.FailErr(t, "decode direct Run outcome", json.Unmarshal([]byte(raw), &directOut))
	if directOut.State != "completed" || directOut.Status != 0 || !strings.Contains(directOut.Stdout, "fixture-python-ok:call-run-explicit") {
		t.Fatalf("direct Run outcome = %+v, want completed status 0 with call-run-explicit marker", directOut)
	}
	if directOut.ProgramID != runner.lastReq.ProgramID || directOut.ProgramID == out.ProgramID {
		t.Fatalf("direct Run ProgramID = %q (req=%q), want distinct ID from %q", directOut.ProgramID, runner.lastReq.ProgramID, out.ProgramID)
	}
	receipts, err = fixture.Recorder.ListSession(t.Context(), sessionID)
	testutil.FailErr(t, "list session receipts after direct Run", err)
	directReceiptID := findRecordedInvocationID(t, receipts, "call-run-explicit")
	if capturedCommandInvocationID != directReceiptID || directReceiptID == runCodeReceiptID {
		t.Fatalf("direct Run command invocation ID = %q, want distinct recorded receipt ID %q (prev %q)", capturedCommandInvocationID, directReceiptID, runCodeReceiptID)
	}
	if runner.lastReq.ToolCtx.Invocation.ID != runner.lastReq.StageExecutionID {
		t.Fatalf("direct Run stage invocation ID = %q, want StageExecutionID %q", runner.lastReq.ToolCtx.Invocation.ID, runner.lastReq.StageExecutionID)
	}
	if runner.lastReq.ToolCtx.Host.SessionOutputDir != fixture.OutputDir || runner.lastReq.ToolCtx.Host.SessionScratchDir != fixture.ScratchDir {
		t.Fatalf("explicit session dirs overwritten: got (%q, %q), want (%q, %q)", runner.lastReq.ToolCtx.Host.SessionOutputDir, runner.lastReq.ToolCtx.Host.SessionScratchDir, fixture.OutputDir, fixture.ScratchDir)
	}
}
