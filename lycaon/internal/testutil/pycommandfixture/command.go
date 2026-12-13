// Package pycommandfixture exercises bundled Python through the registered command entry.
package pycommandfixture

import (
	"context"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"testing"
)

// Bind supplies program services for a toolhost fixture without an application server.
func Bind(t testing.TB, commands *toolhost.CommandServices, sessionID string) *programtest.Fixture {
	t.Helper()
	fixture := programtest.New(t, programtest.Options{Session: sessionID})
	runtime := fixture.Runtime
	testutil.FailErr(t, "compose program services", commands.SetProgramServices(toolhost.ProgramServices{
		Recorder: fixture.Recorder, Blobs: runtime.Blobs, Projector: runtime.Projector,
		Progress: runtime.Progress, Sessions: runtime.Sessions, Provenance: runtime.Provenance,
		SourceObserver: runtime.SourceObserver,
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
	if tc.Effects.Out == nil {
		tc.Effects.Out = &tools.ToolInvocationOut{}
	}
	return registry.Run(ctx, "command", args, tc)
}
