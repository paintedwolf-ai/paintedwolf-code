//go:build linux || darwin

package database

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// unproducedStop is the typed reason a database stop kind has no real-producer
// cell.
type unproducedStop string

// everyDeliveryFresh: each delivery binds a new execution, held review keeps
// the one it bound before the owner runs, and restart recovery republishes
// receipts without invoking the owner. No route hands the owner an execution
// that has already committed, so its replay guard has no real producer.
const everyDeliveryFresh unproducedStop = "every_delivery_fresh"

var unproducedStops = map[shell.ErrorKind]unproducedStop{shell.AlreadyPublished: everyDeliveryFresh}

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
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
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
	if prefix.Refusal.Code != policycode.CommandDatabaseStopped.String() || prefix.CompletedEffects != 1 || prefix.Refusal.Details["database_commits"] != float64(1) {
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
		if unknown.Refusal.Code != policycode.CommandDatabaseStopped.String() || unknown.CompletedEffects != 0 || unknown.Refusal.Details["database_unknown_name"] != true || unknown.Refusal.Details["database_stale"] != nil {
			t.Fatalf("unknown name %s: %+v details=%v", operand, unknown, unknown.Refusal.Details)
		}
	}

	// A duplicate delivery of the same committing program is a new operation:
	// it commits again instead of stopping as a replay of the first.
	for kind, reason := range unproducedStops {
		if reason != everyDeliveryFresh {
			t.Fatalf("%s: unproduced stop reason %q has no check", kind, reason)
		}
		if made := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE repeated(i)'`); made.Status != 0 {
			t.Fatalf("%s: create %+v", kind, made)
		}
		for range 2 {
			if again := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'INSERT INTO repeated VALUES(1)'`); again.Status != 0 || again.Refusal != nil || again.CompletedEffects != 1 {
				t.Fatalf("%s: duplicate delivery %+v", kind, again)
			}
		}
		if rows := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'SELECT COUNT(*) FROM repeated'`); rows.Status != 0 || rows.Stdout != "2\n" {
			t.Fatalf("%s: rows after duplicate delivery %+v", kind, rows)
		}
	}

	reg.Roots[0].Authority = "two"
	stale := stop(`sqlite3 "$db/root.db" 'SELECT 1'`)
	if stale.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || stale.CompletedEffects != 0 || stale.Refusal.Details["database_stale"] != true {
		t.Fatalf("changed binding %+v details=%v", stale, stale.Refusal.Details)
	}
}

const uncertainPublicationChildEnv = "PW_TOOLHOST_UNCERTAIN_PUBLICATION_CONFIRM"

// A commit that fails while SQLite writes the database file leaves the saved
// state unverified. The real producer must report it as a visible stop with no
// recovery step, keep the earlier saved rows and expose none of the failed
// unit. Only a disposable child process gets the file size limit that makes
// the operating system refuse the commit's growth.
func TestDatabaseUncertainPublicationFromRealProducer(t *testing.T) {
	confirm := os.Getenv(uncertainPublicationChildEnv)
	if confirm == "" {
		self, err := os.Executable()
		testutil.FailErr(t, "test binary", err)
		confirm = filepath.Join(t.TempDir(), "confirmed")
		child := exec.CommandContext(t.Context(), self, "-test.run=^"+t.Name()+"$", "-test.v")
		child.Env = append(os.Environ(), uncertainPublicationChildEnv+"="+confirm)
		out, err := child.CombinedOutput()
		if err != nil {
			t.Fatalf("child: %v\n%s", err, out)
		}
		if _, err := os.Stat(confirm); err != nil {
			t.Fatalf("child did not reach the failed commit: %v\n%s", err, out)
		}
		return
	}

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
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
	observations := installDatabaseRecoveryPlane(t, f, nil)

	// The saved database is the largest file the call can grow, so a limit at
	// its current size refuses only the commit's new pages.
	const kept = 8 << 20
	if seed := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'BEGIN; CREATE TABLE kept(b); INSERT INTO kept VALUES(zeroblob(8388608)); COMMIT'`); seed.Status != 0 || seed.Refusal != nil {
		t.Fatalf("seed %+v", seed)
	}
	stored, err := filepath.Glob(filepath.Join(dir, "*.sqlite"))
	testutil.FailErr(t, "stored databases", err)
	var limit int64
	for _, path := range stored {
		info, err := os.Stat(path)
		testutil.FailErr(t, "stored size", err)
		limit = max(limit, info.Size())
	}
	if limit < kept {
		t.Fatalf("seeded database not found among %v (largest %d bytes)", stored, limit)
	}

	raw := func() string {
		var old unix.Rlimit
		testutil.FailErr(t, "getrlimit", unix.Getrlimit(unix.RLIMIT_FSIZE, &old))
		lowered := old
		lowered.Cur = uint64(limit)
		signal.Ignore(syscall.SIGXFSZ)
		defer signal.Reset(syscall.SIGXFSZ)
		testutil.FailErr(t, "setrlimit", unix.Setrlimit(unix.RLIMIT_FSIZE, &lowered))
		defer func() { testutil.FailErr(t, "restore rlimit", unix.Setrlimit(unix.RLIMIT_FSIZE, &old)) }()
		raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" 'INSERT INTO kept VALUES(zeroblob(524288))'`)
		testutil.FailErr(t, "settle", err)
		return raw
	}()

	var out command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	if out.Refusal == nil || out.Refusal.Feedback == "" || out.Refusal.DeliveryFailure != nil {
		t.Fatalf("outcome=%+v rejection=%+v", out, out.Refusal)
	}
	if out.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || out.Refusal.Details["database_uncertain"] != true || out.Refusal.Details["database_commits"] != float64(0) {
		t.Fatalf("failed commit stop %s details=%v", out.Refusal.Code, out.Refusal.Details)
	}
	if got := policycode.CommandDatabaseStateUnverified.UIVisibility(); got != api.ToolResultUiVisibilityNormal {
		t.Fatalf("failed commit stop %s visibility %s", out.Refusal.Code, got)
	}
	if out.CompletedEffects != 0 || out.UncertainEffects != 1 {
		t.Fatalf("failed commit effects completed=%d uncertain=%d", out.CompletedEffects, out.UncertainEffects)
	}
	requireNoRecoveryStep(t, out.Refusal.Code, *observations)
	if after := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'SELECT COUNT(*), SUM(length(b)) FROM kept'`); after.Status != 0 || after.Stdout != "1|8388608\n" {
		t.Fatalf("saved rows after the failed commit %+v", after)
	}
	testutil.FailErr(t, "confirm", os.WriteFile(confirm, nil, 0600))
}

// requireNoRecoveryStep checks the next steps the delivered stop resolved. The
// stopped code always resolves its declared steps; the unverified code
// declares none, so it resolves at most once. Neither may offer a call.
func requireNoRecoveryStep(t *testing.T, code string, observations []oar.ResolvedSteps) {
	t.Helper()
	if len(observations) > 1 || code == policycode.CommandDatabaseStopped.String() && len(observations) != 1 {
		t.Fatalf("%s: resolved next steps %v", code, observations)
	}
	for _, steps := range observations {
		if steps.Err != nil || len(steps.Calls) != 0 {
			t.Fatalf("%s: recovery offered after effects or unverified state: %+v", code, steps)
		}
	}
}

// failedCommit loses the rollback journal of the database at path as soon as a
// statement has one. SQLite then changes the file but cannot finish the commit.
// The person stops the program at that moment.
type failedCommit struct {
	*databaseRegistry
	path string
	stop context.CancelCauseFunc
	lost bool
}

func (r *failedCommit) WithInventory(ctx context.Context, fn func(workspace.Inventory) error) error {
	r.lost = r.lost || os.Remove(r.path+"-journal") == nil
	err := fn(r.Inventory)
	if r.lost && err != nil {
		r.stop(command.ErrProgramInterrupted)
		<-ctx.Done()
	}
	return err
}

// A person who stops a program while its commit fails still learns that the
// saved state is not known.
func TestStoppedProgramReportsAnUnknownCommit(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	reg := &failedCommit{stop: stop, databaseRegistry: &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "bind", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
	if seed := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE kept(n)'`); seed.Status != 0 {
		t.Fatalf("seed %+v", seed)
	}

	reg.path = filepath.Join(dir, frame.Entries()[0].Key+".sqlite")
	raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" 'INSERT INTO kept VALUES(1)'`)
	testutil.FailErr(t, "settle", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	if !errors.Is(context.Cause(ctx), command.ErrProgramInterrupted) || out.State != api.CommandProgramStateInterrupted {
		t.Fatalf("the program was not stopped at its commit: %+v", out)
	}
	if out.UncertainEffects != 1 || out.Refusal == nil || out.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || out.Refusal.Details["database_uncertain"] != true {
		t.Fatalf("outcome %+v, refusal %+v", out, out.Refusal)
	}
}
