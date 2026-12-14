// Package pycommandfixture exercises bundled Python through the registered command entry.
package pycommandfixture

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Bind supplies program services for a toolhost fixture without an application server.
func Bind(t testing.TB, commands *toolhost.CommandServices, sessionID string) *programtest.Fixture {
	t.Helper()
	fixture := programtest.New(t, programtest.Options{Session: sessionID})
	runtime := fixture.Runtime
	testutil.FailErr(t, "compose program services", commands.SetProgramServices(toolhost.ProgramServices{
		Recorder: fixture.Recorder, Blobs: runtime.Blobs, Projector: runtime.Projector,
		Progress: runtime.Progress, Sessions: runtime.Sessions, Provenance: runtime.Provenance,
		SourceObserver: runtime.SourceObserver, SourceRuns: runtime.SourceRuns,
		ExternalHidden: runtime.ExternalHidden, Clock: runtime.Clock,
	}))
	commands.SetBackgroundRegistry(fixture.Background)
	return fixture
}

// Run opens the initiating command receipt and returns the registered handler's result.
func Run(t testing.TB, ctx context.Context, registry *tools.DefaultRegistry, recorder invocation.Recorder, source string, tc tools.ToolContext) (string, error) {
	t.Helper()
	args := map[string]any{"command": source, "python_runtime": command.PythonRuntimeBundled}
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract unavailable")
	}
	parent, err := recorder.Begin(ctx, invocation.Start{ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID, ToolName: "command", Args: args, Contract: contract})
	testutil.FailErr(t, "begin Python command receipt", err)
	tc.Invocation.ID = parent.ID
	// Direct registry fixtures bypass the session host's directory setup.
	if tc.Host.SessionOutputDir == "" {
		tc.Host.SessionOutputDir = t.TempDir()
	}
	if tc.Host.SessionScratchDir == "" {
		tc.Host.SessionScratchDir = t.TempDir()
		testutil.FailErr(t, "prepare command temp", os.Mkdir(enginepaths.ProgramTempUnder(tc.Host.SessionScratchDir), 0o700))
	}
	if tc.Effects.Out == nil {
		tc.Effects.Out = &tools.ToolInvocationOut{}
	}
	return registry.Run(ctx, "command", args, tc)
}

// RunCode executes one bundled Python stage and requires the runtime identity
// to refer to this command's program and child execution.
func RunCode(t testing.TB, registry *tools.DefaultRegistry, recorder invocation.Recorder, code string, tc tools.ToolContext) command.ProgramOutcome {
	t.Helper()
	raw, err := Run(t, t.Context(), registry, recorder, "python3 - <<'PY'\n"+code+"\nPY", tc)
	testutil.FailErr(t, "run bundled Python command", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode Python command outcome", json.Unmarshal([]byte(raw), &out))
	if len(out.PythonRuntimes) != 1 {
		t.Fatalf("expected one Python stage, got %d (state=%s stop=%s)", len(out.PythonRuntimes), out.State, out.StopCode)
	}
	stage := out.PythonRuntimes[0]
	if stage.RuntimeKind != "bundled" || stage.InitiatingTool != "command" || stage.ProgramID == "" || stage.ProgramID != out.ProgramID || stage.StageExecutionID == "" || stage.ExecutionID == "" {
		t.Fatalf("missing Python program or execution identity: %+v", stage)
	}
	return out
}
