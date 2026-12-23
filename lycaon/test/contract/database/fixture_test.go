package database

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

type databaseRegistry struct{ workspace.Inventory }

func (r *databaseRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

// databaseFixture owns database-specific profile, root, and customization state
// over the shared real-host contract fixture.
type databaseFixture struct {
	*toolfixture.ProgramFixture
	Boundary       *sandbox.Boundary
	Database       *db.Store
	Recorder       *invocation.SQLRecorder
	Session        string
	Dir            string
	ScratchDir     string
	OutputDir      string
	defaultProfile sandbox.ToolProfile
}

func newComposedProgramFixture(t *testing.T, toolsEnabled ...string) *databaseFixture {
	t.Helper()
	pf := toolfixture.NewProgramFixture(t)
	for _, name := range toolsEnabled {
		if name == "http_request" {
			pf.EnableHTTP(t)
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
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "fixture"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}},
			ActiveRootID: "r1",
		},
		// The profile policy has no records gate of its own.
		Host: tools.InvocationHost{RecordsApprovalGate: settings.NewRuleApprovalGate(nil, settingstest.EmptySources())},
	}
	return f.InvokeToolContext(t, ctx, tool, args, tc)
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
