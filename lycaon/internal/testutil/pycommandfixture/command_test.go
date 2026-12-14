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
	if req.ToolCtx.Effects.Out != nil {
		req.ToolCtx.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
			o.Facts = o.Facts.WithPythonStageRuntimes(guidance.PythonStageRuntimeFact{
				Command:          req.CommandName,
				InitiatingTool:   req.InitiatingTool,
				ProgramID:        req.ProgramID,
				StageExecutionID: req.StageExecutionID,
				RuntimeKind:      "bundled",
				ExecutionID:      "py-exec-fixture",
				ReceiptID:        "py-receipt-fixture",
				CleanCompletion:  true,
			})
		})
	}
	return command.PythonExecutionResponse{
		ExitCode:       0,
		Stdout:         "fixture-python-ok\n",
		ExecutionID:    "py-exec-fixture",
		ReceiptID:      "py-receipt-fixture",
		Backend:        "wasm",
		EngineTag:      "fixture",
		RuntimeImageID: "fixture-image",
	}, nil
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

	runner := &recordingBundledPythonRunner{}
	fixture.Runtime.PortablePython = runner
	testutil.FailErr(t, "register command entry", fixture.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return fixture.Runtime.Run(ctx, "command", args, tc)
	}))

	wsDir := fixture.Dir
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
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "root", Path: wsDir, IsPrimary: true}},
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"command"},
			},
		}
	}

	// RunCode exercises Bind + Run + directory setup defaults (omitted SessionOutputDir,
	// SessionScratchDir, and Effects.Out) through the registered command handler.
	tc := baseTC("call-runcode-defaults")
	out := pycommandfixture.RunCode(t, fixture.Runtime.Registry, fixture.Recorder, `print("hello from fixture")`, tc)
	if out.State != "completed" || out.Status != 0 {
		t.Fatalf("RunCode outcome = %+v, want completed status 0", out)
	}
	if !strings.Contains(out.Stdout, "fixture-python-ok") {
		t.Fatalf("RunCode stdout = %q, want fixture-python-ok", out.Stdout)
	}
	if runner.calls != 1 {
		t.Fatalf("runner calls = %d, want 1", runner.calls)
	}
	if runner.lastReq.ToolCtx.Invocation.ID == "" {
		t.Fatal("initiating command invocation ID was not linked into Python execution request")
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
	if stage.RuntimeKind != "bundled" || stage.InitiatingTool != "command" || stage.ProgramID != out.ProgramID || stage.StageExecutionID == "" || stage.ExecutionID == "" {
		t.Fatalf("unexpected Python runtime identity: %+v", stage)
	}

	// Explicit directories and direct Run invocation preserve caller paths and receipt linkage.
	tcExplicit := baseTC("call-run-explicit")
	tcExplicit.Host.SessionOutputDir = fixture.OutputDir
	tcExplicit.Host.SessionScratchDir = fixture.ScratchDir
	tcExplicit.Effects.Out = &tools.ToolInvocationOut{}

	raw, err := pycommandfixture.Run(t, t.Context(), fixture.Runtime.Registry, fixture.Recorder, `python3 -c 'print(1)'`, tcExplicit)
	testutil.FailErr(t, "direct Run", err)
	var directOut command.ProgramOutcome
	testutil.FailErr(t, "decode direct Run outcome", json.Unmarshal([]byte(raw), &directOut))
	if directOut.ProgramID == "" || directOut.ProgramID == out.ProgramID {
		t.Fatalf("direct Run ProgramID = %q, want distinct non-empty ID from %q", directOut.ProgramID, out.ProgramID)
	}
	if runner.lastReq.ToolCtx.Host.SessionOutputDir != fixture.OutputDir || runner.lastReq.ToolCtx.Host.SessionScratchDir != fixture.ScratchDir {
		t.Fatalf("explicit session dirs overwritten: got (%q, %q), want (%q, %q)", runner.lastReq.ToolCtx.Host.SessionOutputDir, runner.lastReq.ToolCtx.Host.SessionScratchDir, fixture.OutputDir, fixture.ScratchDir)
	}
}
