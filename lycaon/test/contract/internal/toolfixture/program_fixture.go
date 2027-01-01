package toolfixture

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramFixture runs public command programs against the real native owners,
// profile policy, SQL receipts and captured output. Callers supply their roots.
type ProgramFixture struct {
	Host      *toolhost.Runtime
	Seed      *programtest.Fixture
	Configure func(*tools.ToolContext)
	calls     int
}

func NewProgramFixture(t *testing.T) *ProgramFixture {
	t.Helper()
	seed := programtest.New(t, programtest.Options{})
	host := ContractToolRuntime(t)
	host.Commands.SetBackgroundRegistry(seed.Background)
	f := &ProgramFixture{Host: host, Seed: seed}
	f.composeServices(t)
	return f
}

func (f *ProgramFixture) composeServices(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "compose contract command services", f.Host.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder: f.Seed.Recorder, Blobs: f.Seed.Runtime.Blobs, Projector: f.Seed.Runtime.Projector,
		Progress: f.Seed.Runtime.Progress, Sessions: f.Seed.Runtime.Sessions,
		Provenance: f.Seed.Runtime.Provenance, SourceObserver: f.Seed.Runtime.SourceObserver,
		// Contract programs finish inline however long a loaded runner takes.
		Clock: programtest.NewManualClock(),
	}))
}

// EnableHTTP binds the real HTTP owner and recomposes command services through
// the shared setup path.
func (f *ProgramFixture) EnableHTTP(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "register HTTP owner", f.Host.RegisterHTTP(httpaction.Deps{Boundary: f.Host.Boundary}))
	f.composeServices(t)
}

// Invoke preserves the supplied scope and profile while supplying the actual
// parent model receipt and session ownership required by the command entry.
func (f *ProgramFixture) Invoke(t *testing.T, source string, tc tools.ToolContext) (command.ProgramOutcome, error) {
	t.Helper()
	var outcome command.ProgramOutcome
	text, err := f.InvokeTool(t, "command", map[string]any{"command": source}, tc)
	if err != nil {
		return outcome, err
	}
	testutil.FailErr(t, "decode command contract outcome", json.Unmarshal([]byte(text), &outcome))
	return outcome, nil
}

// InvokeTool calls one tool through the served executor with the seeded
// session, project and parent model receipt.
func (f *ProgramFixture) InvokeTool(t *testing.T, tool string, args map[string]any, tc tools.ToolContext) (string, error) {
	t.Helper()
	return f.InvokeToolContext(t, t.Context(), tool, args, tc)
}

// InvokeToolContext calls one tool with an explicit caller execution context
// while recording the initiating receipt on the test context so cancellation
// does not drop receipt state.
func (f *ProgramFixture) InvokeToolContext(t testing.TB, ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) (string, error) {
	t.Helper()
	f.calls++
	callID := fmt.Sprintf("contract-program-%d", f.calls)
	contract, _ := toolcontract.Lookup(tool)
	//nolint:contextcheck // The test context keeps the initiating receipt available after execution cancellation.
	parent, err := f.Seed.Recorder.Begin(t.Context(), invocation.Start{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Seed.Session, ToolCallID: callID, ToolName: tool, Args: args, Contract: contract})
	testutil.FailErr(t, "begin contract receipt", err)
	tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.ToolCallID = testdbseed.DefaultProjectID, f.Seed.Session, callID
	if tc.Identity.Agent == "" {
		tc.Identity.Agent = "implement"
	}
	tc.Invocation = tools.RecordedInvocation(parent, f.Seed.Recorder, testdbseed.DefaultProjectID, f.Seed.Session, tc.Identity.MessageID, callID, tool, parent.ArgsDigest, contract)
	tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tc.Host.SessionScratchDir, tc.Host.SessionOutputDir = f.Seed.ScratchDir, f.Seed.OutputDir
	if f.Configure != nil {
		f.Configure(&tc)
	}
	return f.Host.Executor.Invoke(ctx, tool, args, tc)
}
