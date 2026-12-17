package toolhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Stops raised by the real producer and settlement carry the facts their
// recovery depends on: a committed prefix keeps its effects and gets no
// discovery, a name outside the view says nothing about saved state, and a
// binding that changed after capture is reported as unverified state with no
// inspection offered.
func TestDatabaseStopsFromRealProducers(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}, {ID: "r2", Label: "hidden", Variable: "hidden", Authority: "one"}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "bind", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
	observations := installDatabaseRecoveryPlane(t, f, nil)

	stop := func(script string) command.ProgramOutcome {
		t.Helper()
		*observations = nil
		raw, err := f.Call(t, ctx, script)
		testutil.FailErr(t, "settle", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
		if out.Refusal == nil || out.Refusal.Feedback == "" || out.Refusal.DeliveryFailure != nil {
			t.Fatalf("%s: outcome=%+v rejection=%+v", script, out, out.Refusal)
		}
		requireNoRecoveryStep(t, out.Refusal.Code, *observations)
		return out
	}

	prefix := stop(`sqlite3 "$db/root.db" 'CREATE TABLE prefix(i); SELECT unlisted FROM prefix'`)
	if prefix.Refusal.Code != DatabaseStoppedCode || prefix.CompletedEffects != 1 || prefix.Refusal.Details["database_commits"] != float64(1) {
		t.Fatalf("committed prefix %+v details=%v", prefix, prefix.Refusal.Details)
	}
	if kept := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT COUNT(*) FROM sqlite_schema WHERE name='prefix'"`); kept.Status != 0 || kept.Stdout != "1\n" {
		t.Fatalf("committed prefix lost %+v", kept)
	}

	// A name resolves without regard to case. Any other name, including a
	// hidden root's, is unknown in the same way.
	if folded := callComposedProgram(t, f, `sqlite3 "$db/ROOT.db" "SELECT COUNT(*) FROM sqlite_schema WHERE name='prefix'"`); folded.Status != 0 || folded.Stdout != "1\n" {
		t.Fatalf("case-folded name %+v", folded)
	}
	for _, operand := range []string{`"$db/rot.db"`, `"$db/hidden.db"`, `"$db/root"`, `"$db/root.sqlite"`, `"$db/bindings.sqlite"`} {
		unknown := stop(`sqlite3 ` + operand + ` 'SELECT 1'`)
		if unknown.Refusal.Code != projectpaths.DatabaseNameUnknownCode || unknown.CompletedEffects != 0 || unknown.Refusal.Details["database_stale"] != nil {
			t.Fatalf("unknown name %s: %+v details=%v", operand, unknown, unknown.Refusal.Details)
		}
	}

	reg.Roots[0].Authority = "two"
	stale := stop(`sqlite3 "$db/root.db" 'SELECT 1'`)
	if stale.Refusal.Code != DatabaseStateUnverifiedCode || stale.CompletedEffects != 0 || stale.Refusal.Details["database_stale"] != true {
		t.Fatalf("changed binding %+v details=%v", stale, stale.Refusal.Details)
	}
}

// requireNoRecoveryStep checks the next steps the delivered stop resolved. The
// stopped code always resolves its declared steps; the unverified code
// declares none, so it resolves at most once. Neither may offer a call.
func requireNoRecoveryStep(t *testing.T, code string, observations []oar.ResolvedSteps) {
	t.Helper()
	if len(observations) > 1 || code == DatabaseStoppedCode && len(observations) != 1 {
		t.Fatalf("%s: resolved next steps %v", code, observations)
	}
	for _, steps := range observations {
		if steps.Err != nil || len(steps.Calls) != 0 {
			t.Fatalf("%s: recovery offered after effects or unverified state: %+v", code, steps)
		}
	}
}
