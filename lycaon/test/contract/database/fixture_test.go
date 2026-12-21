package database

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

type databaseRegistry struct{ workspace.Inventory }

func (r *databaseRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

// databaseFixture owns the real-host runtime and seeded session/database state
// for black-box database integration contracts.
type databaseFixture struct {
	*toolfixture.ProgramFixture
	Boundary       *sandbox.Boundary
	Database       *db.Store
	Recorder       *invocation.SQLRecorder
	Session        string
	Dir            string
	ScratchDir     string
	OutputDir      string
	Configure      func(*tools.ToolContext)
	defaultProfile sandbox.ToolProfile
	calls          int
}

func newComposedProgramFixture(t *testing.T, toolsEnabled ...string) *databaseFixture {
	t.Helper()
	pf := toolfixture.NewProgramFixture(t)
	pf.Host.Commands.SetBackgroundRegistry(pf.Seed.Background)
	for _, name := range toolsEnabled {
		if name == "http_request" {
			testutil.FailErr(t, "register HTTP owner", pf.Host.RegisterHTTP(httpaction.Deps{Boundary: pf.Host.Boundary}))
			testutil.FailErr(t, "recompose contract command services", pf.Host.Commands.SetProgramServices(toolhost.ProgramServices{
				Recorder: pf.Seed.Recorder, Blobs: pf.Seed.Runtime.Blobs, Projector: pf.Seed.Runtime.Projector,
				Progress: pf.Seed.Runtime.Progress, Sessions: pf.Seed.Runtime.Sessions,
				Provenance: pf.Seed.Runtime.Provenance, SourceObserver: pf.Seed.Runtime.SourceObserver,
				Clock: programtest.NewManualClock(),
			}))
		}
	}
	classes, err := toolcontract.NewCommandEffects(
		toolcontract.CommandReadOnly,
		toolcontract.CommandMutation,
		toolcontract.CommandExternalExec,
	)
	testutil.FailErr(t, "compile profile effects", err)
	allowed := map[string]bool{
		"command":      true,
		"python":       true,
		"verify":       true,
		"summarize":    true,
		"survey_repo":  true,
		"code_rewrite": true,
		"wait":         true,
	}
	for _, name := range toolsEnabled {
		allowed[name] = true
	}
	profile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          allowed,
		WaitConditions: []string{"process_done"},
		CommandEffects: classes,
	}
	f := &databaseFixture{
		ProgramFixture: pf,
		Boundary:       pf.Host.Boundary,
		Database:       pf.Seed.Database,
		Recorder:       pf.Seed.Recorder,
		Session:        pf.Seed.Session,
		Dir:            pf.Seed.Dir,
		ScratchDir:     pf.Seed.ScratchDir,
		OutputDir:      pf.Seed.OutputDir,
		defaultProfile: profile,
	}
	f.ResetProfile()
	pf.Host.Executor.Metadata.SetPolicy(toolprofiles.NewProfilePolicyEngine(pf.Host.Boundary))
	return f
}

func (f *databaseFixture) ResetProfile() {
	profile := f.defaultProfile
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{profile}
	})
}

func (f *databaseFixture) Call(t testing.TB, ctx context.Context, source string) (string, error) {
	t.Helper()
	return f.Invoke(t, ctx, "command", map[string]any{"command": source})
}

func (f *databaseFixture) Invoke(t testing.TB, ctx context.Context, tool string, args map[string]any) (string, error) {
	t.Helper()
	f.calls++
	callID := fmt.Sprintf("db-contract-%d", f.calls)
	contract, _ := toolcontract.Lookup(tool)
	//nolint:contextcheck // The test context keeps the initiating receipt available after execution cancellation.
	parent, err := f.Recorder.Begin(t.Context(), invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  f.Session,
		ToolCallID: callID,
		ToolName:   tool,
		Args:       args,
		Contract:   contract,
	})
	testutil.FailErr(t, "begin model receipt", err)
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}},
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
	}
	tc.Identity.Agent = "fixture"
	tc.Identity.ProjectID = testdbseed.DefaultProjectID
	tc.Identity.SessionID = f.Session
	tc.Identity.ToolCallID = callID
	tc.Invocation.ID = parent.ID
	tc.Host.SessionScratchDir = f.ScratchDir
	tc.Host.SessionOutputDir = f.OutputDir
	if f.Configure != nil {
		f.Configure(&tc)
	}
	return f.Host.Executor.Invoke(ctx, tool, args, tc)
}

func (f *databaseFixture) Delivered() []evidence.Record {
	return f.Seed.Delivered()
}

func (f *databaseFixture) Executions(t *testing.T) map[string]string {
	t.Helper()
	return f.Seed.Executions(t)
}

func (f *databaseFixture) Programs(t *testing.T) []string {
	t.Helper()
	return f.Seed.Programs(t)
}

func callComposedProgram(t *testing.T, f *databaseFixture, source string) command.ProgramOutcome {
	t.Helper()
	raw, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run composed program", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(raw), &outcome))
	return outcome
}

func databaseCacheBudget(t *testing.T) relation.Budget {
	t.Helper()
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "catalog program memory limits", err)
	mem, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	return projectpaths.DatabaseBudget{Memory: mem}
}

// Keep toolhost imported directly as the real host under contract.
var _ *toolhost.Runtime
