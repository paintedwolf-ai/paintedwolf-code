package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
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
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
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
		if out.Status == 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.StopCode != "COMMAND_DATABASE_STOPPED" {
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
