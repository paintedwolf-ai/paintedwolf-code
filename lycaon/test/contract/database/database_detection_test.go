package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testsetup/relationships"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type observedDatabaseGate struct {
	hitl.ApprovalGate
	mu     sync.Mutex
	stages []toolcontract.ExecutionStage
}

func (g *observedDatabaseGate) Evaluate(_ context.Context, a hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stages = append(g.stages, toolcontract.CloneExecutionStages(a.Invocation.BoundStages)...)
	return &hitl.ApprovalResult{}, nil
}
func (g *observedDatabaseGate) take() []toolcontract.ExecutionStage {
	g.mu.Lock()
	defer g.mu.Unlock()
	stages := g.stages
	g.stages = nil
	return stages
}

func TestDatabaseReachAdmission(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "bind", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }
	gate := new(observedDatabaseGate)
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	for _, tc := range []struct {
		script          string
		local, redirect bool
	}{
		{`sqlite3 -readonly "$db/root.db" 'select 123'`, true, false},
		{`printf "select 123;" | sqlite3 -readonly "$db/root.db"`, false, false},
		{`sqlite3 -readonly "$db/root.db" 'select 123' > "$scratch/result.txt"`, true, true},
	} {
		raw, err := f.Call(t, ctx, tc.script)
		testutil.FailErr(t, "execute", err)
		var result command.ProgramOutcome
		testutil.FailErr(t, "result", json.Unmarshal([]byte(raw), &result))
		if result.Status != 0 {
			t.Fatalf("failed %s %+v", tc.script, result)
		}
		stages := gate.take()
		var observed, redirect bool
		for _, stage := range stages {
			t.Logf("program=%s reached=%s child=%s local=%t status=%d", result.ProgramID, stage.OperationID, stage.ExecutionID, stage.SessionDatabase(), result.Status)
			if stage.OperationID == "sqlite3" {
				observed = true
				if stage.CommandLine == "" || stage.SessionDatabase() != tc.local {
					t.Fatalf("%s invalid proof %+v", tc.script, stage)
				}
			} else if stage.SessionDatabase() {
				t.Fatalf("sibling inherited proof %+v", stage)
			}
			if len(stage.Argv) > 0 && stage.Argv[0] == ">" {
				redirect = true
			}
		}
		if !observed || redirect != tc.redirect {
			t.Fatalf("missing child %s stages=%+v", tc.script, stages)
		}
	}

	expectBatch := func() {
		t.Helper()
		stages := gate.take()
		for _, st := range stages {
			if st.SessionDatabase() && st.CommandLine != "" {
				t.Logf("DDL owner=%s child=%s local=%t", st.OperationID, st.ExecutionID, st.SessionDatabase())
				return
			}
		}
		t.Fatalf("missing managed batch %+v", stages)
	}
	create := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE invoices AS SELECT 1 AS amount'`)
	if create.Status != 0 || create.CompletedEffects != 1 {
		t.Fatalf("create %#v", create)
	}
	expectBatch()
	const drop = `sqlite3 "$db/root.db" 'DROP TABLE invoices'`
	raw, err := f.Call(t, ctx, drop)
	testutil.FailErr(t, "expected settled destructive review", err)
	{
		var out command.ProgramOutcome
		testutil.FailErr(t, "denial", json.Unmarshal([]byte(raw), &out))
		t.Logf("unapproved program=%s status=%d stop=%s committed=%d", out.ProgramID, out.Status, out.StopCode, out.CompletedEffects)
		if out.Status == 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.StopCode != policycode.CommandDatabaseStopped.String() {
			t.Fatalf("drop before approval %+v", out)
		}
	}
	expectBatch()
	entry, err := frame.Lookup("root.db")
	testutil.FailErr(t, "entry", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	budget := projectpaths.DatabaseBudget{Memory: memory}
	review, err := frame.ReviewOperand(entry, budget, false)
	testutil.FailErr(t, "inspect", err)
	metadata, err := shell.Inspect(ctx, review)
	testutil.FailErr(t, "current", err)
	queue, err := frame.PendingWrites(ctx, entry, metadata.Generation, budget)
	testutil.FailErr(t, "pending", err)
	if len(queue) != 1 || len(queue[0].Impacts) != 1 || queue[0].Impacts[0].Table != "invoices" || queue[0].Impacts[0].Effect != "drop table" || queue[0].Impacts[0].Rows != 1 {
		t.Fatalf("destructive write skipped review %+v", queue)
	}
	_, err = frame.DecideWrite(ctx, entry, metadata.Generation, queue[0].ID, queue[0].Digest, true, budget)
	testutil.FailErr(t, "consent", err)
	if approved := callComposedProgram(t, f, drop); approved.Status != 0 || approved.CompletedEffects != 1 {
		t.Fatalf("retry %+v", approved)
	}
	expectBatch()
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT COUNT(*) FROM sqlite_schema WHERE name='invoices'"`); got.Status != 0 || got.Stdout != "0\n" {
		t.Fatalf("authorized drop missing %+v", got)
	}
}

// Stock policy observes a settled child of the submitted program. Capture the
// structured action, then independently run it in the same read-only registry.
func exerciseDatabaseRecovery(t *testing.T, ctx context.Context, f *databaseFixture) {
	t.Helper()
	// Preserve the ordinary active-catalog path, then exercise installed
	// variants with the same authority, command and underlying source.
	runDatabaseRecovery(t, ctx, f, nil, "targeted")
	for _, owner := range []string{"stock", relationships.Trace, relationships.Dedicated} {
		for _, recovery := range []string{"targeted", "tables"} {
			t.Run(owner+"/"+recovery, func(t *testing.T) {
				catalog := installDatabaseCandidate(t, owner, recovery)
				roster, diags := extpacks.LoadEffectiveSkills(catalog)
				if len(diags) != 0 {
					t.Fatalf("skills: %v", diags)
				}
				found := false
				for _, skill := range roster {
					if skill.Name == relationships.Dedicated {
						found = true
					}
				}
				if found != (owner == relationships.Dedicated) {
					t.Fatal("skill registration leaked across candidates")
				}
				runDatabaseRecovery(t, ctx, f, catalog, recovery)
			})
		}
	}
}

// installDatabaseRecoveryPlane delivers rejections through effective policy and
// records the next steps resolved for either database stop code.
func installDatabaseRecoveryPlane(t *testing.T, f *databaseFixture, catalog *extpacks.EffectiveCatalog) *[]oar.ResolvedSteps {
	t.Helper()
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load", err)
	var rules *oar.RuleSet
	if catalog == nil {
		rules, err = loader.LoadEffectivePolicy()
	} else {
		rules, err = loader.LoadEffectivePolicyWithCatalog(catalog)
	}
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	f.Host.Executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)})
	t.Cleanup(func() { f.Host.Executor.Rejections.SetBlockPlane(nil) })
	observed := new([]oar.ResolvedSteps)
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if r.ID == policycode.CommandDatabaseStopped.String() || r.ID == policycode.CommandDatabaseStateUnverified.String() {
			*observed = append(*observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	return observed
}

func runDatabaseRecovery(t *testing.T, ctx context.Context, f *databaseFixture, catalog *extpacks.EffectiveCatalog, recovery string) {
	t.Helper()
	observations := installDatabaseRecoveryPlane(t, f, catalog)
	reach := promptstest.StockToolReach(t, "command").WithProgramTable(promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}))
	columnWitness := "callee_id"
	if recovery == "tables" {
		columnWitness = "calls"
	}
	for _, tc := range []struct {
		script  string
		kind    shell.ErrorKind
		revoke  bool
		witness string
	}{
		{`sqlite3 "$db/root.db" 'create table x(i)'`, shell.ReadOnly, false, "calls"},
		{`printf 'select 1;create table y(i);' | sqlite3 "$db/root.db"`, shell.ReadOnly, false, ""},
		{`sqlite3 "$db/root.db" 'select * from missing'`, shell.UnknownObject, false, "calls"},
		{`sqlite3 "$db/root.db" 'select unlisted from calls'`, shell.UnknownObject, false, columnWitness},
		{`sqlite3 "$db/root.db" 'select unlisted from calls'`, shell.UnknownObject, true, ""},
		{`sqlite3 "$db/root.db" 'select 1; select unlisted from calls'`, shell.UnknownObject, false, ""},
		{`printf 'select unlisted from calls;' | sqlite3 "$db/root.db"`, shell.UnknownObject, false, ""},
	} {
		bound := reach
		if tc.revoke {
			bound = reach.WithProgramTable(nil)
		}
		*observations = nil
		raw, err := f.Call(t, toolreach.WithRequest(ctx, bound), tc.script)
		testutil.FailErr(t, "settle failed query", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode disposition", json.Unmarshal([]byte(raw), &out))
		if out.Status == 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.Refusal == nil || out.Refusal.Code != policycode.CommandDatabaseStopped.String() || out.Refusal.DeliveryFailure != nil || out.Refusal.Details["database_kind"] != string(tc.kind) || out.Refusal.Feedback == "" || len(*observations) != 1 {
			t.Fatalf("%s: outcome=%+v rejection=%+v observations=%v", tc.script, out, out.Refusal, *observations)
		}
		// The effects sentence is chosen from these ledger facts, never from
		// the stop cause; a refused read must carry its settled zero counts.
		if out.Refusal.Details["program_effects_final"] != true || out.Refusal.Details["program_completed_effects"] != float64(0) || out.Refusal.Details["program_uncertain_effects"] != float64(0) {
			t.Fatalf("%s: effect facts %v/%v/%v", tc.script, out.Refusal.Details["program_effects_final"], out.Refusal.Details["program_completed_effects"], out.Refusal.Details["program_uncertain_effects"])
		}
		steps := (*observations)[0]
		testutil.FailErr(t, "resolve action", steps.Err)
		t.Logf("rejected %s stage=%v effects=%d calls=%v", tc.kind, out.Refusal.Details["database_statement"], out.CompletedEffects, steps.Calls)
		if tc.witness == "" {
			if len(steps.Calls) != 0 {
				t.Fatalf("unsafe action %v", steps.Calls)
			}
			continue
		}
		if len(steps.Calls) != 1 || steps.Calls[0].Tool != "command" || steps.Calls[0].Program != "sqlite3" || steps.Calls[0].Partial {
			t.Fatalf("missing action %+v", steps)
		}
		script, _ := steps.Calls[0].Args["command"].(string)
		result := callComposedProgram(t, f, script)
		if tc.witness == "calls" && strings.Contains(result.Stdout, "callee_id") {
			t.Fatalf("expected inventory but received schema: %s", result.Stdout)
		}
		if result.Status != 0 || !strings.Contains(result.Stdout, tc.witness) || result.CompletedEffects != 0 || result.UncertainEffects != 0 {
			t.Fatalf("inspection %q: %+v", script, result)
		}
	}
}

// Stage the installed sidecar's complete config tree once per candidate.
// Projection sweeps use only the in-memory fixture and start no processes.
func installDatabaseCandidate(t *testing.T, owner, recovery string) *extpacks.EffectiveCatalog {
	t.Helper()
	root := filepath.Join(t.TempDir(), "candidate")
	script := filepath.Join(testutil.CheckoutRoot(t), "scripts", "coordinator-benchmark", "workspace_candidates.py")
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", script, "--root", root, "--skill", owner, "--recovery", recovery)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage installed trial config: %v (%s)", err, raw)
	}
	var receipt struct {
		Config  string                            `json:"config_sha256"`
		Changes map[string]struct{ After string } `json:"changes"`
	}
	testutil.FailErr(t, "decode candidate inventory", json.Unmarshal(raw, &receipt))
	t.Logf("skill=%s recovery=%s config_sha256=%s changes=%v", owner, recovery, receipt.Config, receipt.Changes)
	if owner == "stock" {
		owner = ""
	}
	expected := relationships.Resources(t, owner, recovery == "tables")
	if len(receipt.Config) != 64 || len(receipt.Changes) != len(expected) {
		t.Fatal("missing identity or unexpected config changes")
	}
	// Check actual resource restoration, including absence of a file that
	// exists solely in a candidate. Generation arithmetic alone cannot prove it.
	snapshot := func() map[config.Rel]string {
		out := map[config.Rel]string{}
		for path := range expected {
			body, readErr := config.Read(path)
			if errors.Is(readErr, fs.ErrNotExist) {
				continue
			}
			testutil.FailErr(t, "inspect resource state", readErr)
			out[path] = string(body)
		}
		return out
	}
	before := snapshot()
	t.Cleanup(func() {
		if !maps.Equal(before, snapshot()) {
			t.Error("candidate resources escaped trial")
		}
	})
	configtest.Use(t, os.DirFS(filepath.Join(root, config.ConfigDirName)))
	for name, body := range expected {
		data, err := config.Read(name)
		testutil.FailErr(t, "read installed candidate", err)
		if string(data) != body || receipt.Changes[name.String()].After != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Fatalf("unexpected payload for %s", name)
		}
	}
	catalog, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve installed catalog", err)
	return catalog
}
