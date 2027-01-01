//go:build linux || darwin

package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// unproducedStop is the typed reason a database stop kind has no real-producer
// cell.
type unproducedStop string

// Each delivery binds a fresh execution. Restart recovery republishes
// receipts without invoking the owner, so it cannot trigger the replay guard.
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
		if unknown.Refusal.Code != policycode.CommandDatabaseNameUnknown.String() || unknown.CompletedEffects != 0 || unknown.Refusal.Details["database_reason"] != nil {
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
	if stale.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || stale.CompletedEffects != 0 || stale.Refusal.Details["database_reason"] != string(shell.Stale) {
		t.Fatalf("changed binding %+v details=%v", stale, stale.Refusal.Details)
	}
}

// databaseWorld is what the host sees between two commands.
type databaseWorld struct {
	f   *databaseFixture
	dir string
	reg *databaseRegistry
}

// saved returns the path of the one database a command has written.
func (w databaseWorld) saved(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(w.dir, "*.sqlite"))
	testutil.FailErr(t, "stored databases", err)
	files = slices.DeleteFunc(files, func(path string) bool { return filepath.Base(path) == "bindings.sqlite" })
	if len(files) != 1 {
		t.Fatalf("saved databases %v", files)
	}
	return files[0]
}

// databaseStopProducers holds a program for each reason a stop can give, after
// an optional change to the host's world.
var databaseStopProducers = map[shell.ErrorKind]struct {
	script string
	before func(*testing.T, databaseWorld)
}{
	shell.ReadOnly:               {script: `sqlite3 -readonly "$db/root.db" 'CREATE TABLE x(i)'`},
	shell.Unsupported:            {script: `sqlite3 "$db/root.db" '.shell ls'`},
	shell.Syntax:                 {script: `sqlite3 "$db/root.db" 'SELECT ('`},
	shell.UnknownObject:          {script: `sqlite3 "$db/root.db" 'SELECT i FROM absent'`},
	shell.ValueCount:             {script: `sqlite3 "$db/root.db" 'INSERT INTO kept(i) VALUES(2, 3)'`},
	shell.AttachRefused:          {script: `sqlite3 "$db/root.db" "ATTACH './other.db' AS other"`},
	shell.Admission:              {script: `sqlite3 "$db/root.db" 'DELETE FROM calls'`},
	shell.UncommittedTransaction: {script: `sqlite3 "$db/root.db" 'BEGIN; INSERT INTO kept VALUES(2)'`},
	shell.Execution:              {script: `sqlite3 "$db/root.db" 'INSERT INTO kept VALUES(1)'`},
	shell.BudgetExceeded:         {script: `sqlite3 "$db/root.db" 'SELECT length(zeroblob(2000000000))'`},
	// Each new scope check sees a different definition. A notice alone
	// could describe an old edit and must not stop the second statement.
	shell.SourceChanged: {script: `sqlite3 "$db/root.db" "SELECT count(*) FROM definitions WHERE path='source.go'; SELECT count(*) FROM definitions"`, before: func(t *testing.T, w databaseWorld) {
		profile := w.f.defaultProfile
		var mu sync.Mutex
		revision := 0
		w.f.Boundary.SetProfileSource(func(ctx context.Context, _ string) []sandbox.ToolProfile {
			mu.Lock()
			revision++
			body := fmt.Sprintf("package src\nfunc Caller%d(){}\n", revision)
			err := os.WriteFile(filepath.Join(w.f.Dir, "source.go"), []byte(body), 0600)
			mu.Unlock()
			if err != nil {
				t.Errorf("change source between reads: %v", err)
			}
			repochange.Notify(ctx, repochange.Event{ProjectDir: w.f.Dir, Kind: repochange.WorktreeChanged})
			return []sandbox.ToolProfile{profile}
		})
	}},
	// The first statement's evidence is incomplete, so output that nothing
	// reads any more is not a clean end.
	shell.Interrupted: {script: `sqlite3 "$db/root.db" 'SELECT count(*) FROM calls; WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<100000) SELECT i FROM n' | head -n 1`},
	shell.Busy: {script: `sqlite3 "$db/root.db" 'INSERT INTO kept VALUES(2)'`, before: func(t *testing.T, w databaseWorld) {
		other, err := sql.Open("sqlite", "file:"+w.saved(t)+"?_txlock=immediate")
		testutil.FailErr(t, "open the saved database", err)
		t.Cleanup(func() { testutil.FailErr(t, "close the saved database", other.Close()) })
		held, err := other.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "hold its write lock", err)
		t.Cleanup(func() { _ = held.Rollback() })
	}},
	// An earlier call of the chat still has its commit open.
	shell.RecordsHeld: {script: `sqlite3 "$db/` + workspace.RecordsName + `" "INSERT INTO shared_findings(summary, body) VALUES ('later', 'text')"`, before: func(t *testing.T, w databaseWorld) {
		bench := recordcommitstest.New(t, w.f.Session)
		bench.After = recordcommitstest.Expired
		bench.Roots = busyRoot{}
		bench.Open()
		earlier := bench.Store.Begin(w.f.Session, "earlier", "fixture")
		proposal, err := earlier.Propose(t.Context(), "earlier", []recordrelations.WriteRequest{{
			Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Op: recordrelations.RequestInsert,
			Columns: []string{"summary"}, Values: map[string]any{"finding_id": "earlier", "summary": "earlier"}, ID: "earlier", Settles: recordrelations.SettleCommit,
		}}, recordcommits.Admission{})
		testutil.FailErr(t, "propose the earlier commit", err)
		_, err = earlier.Prepare(t.Context(), proposal, "root", 1)
		testutil.FailErr(t, "prepare the earlier commit", err)
		writeRecords(w, bench, nil)
	}},
	shell.RecordsFailed: {script: `sqlite3 "$db/` + workspace.RecordsName + `" "INSERT INTO shared_findings(summary, body) VALUES ('later', 'text')"`, before: func(t *testing.T, w databaseWorld) {
		bench := recordcommitstest.New(t, w.f.Session)
		bench.Open()
		writeRecords(w, bench, errors.New("the access of this call could not be read"))
	}},
	shell.Recovery: {script: `sqlite3 "$db/root.db" 'SELECT i FROM kept'`, before: func(t *testing.T, w databaseWorld) {
		testutil.FailErr(t, "empty the saved database", os.Truncate(w.saved(t), 0))
	}},
	shell.Unreadable: {script: `sqlite3 "$db/root.db" 'SELECT i FROM kept'`, before: func(t *testing.T, w databaseWorld) {
		path := w.saved(t)
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read the saved database", err)
		testutil.FailErr(t, "write a copy", os.WriteFile(path+".copy", body, 0600))
		testutil.FailErr(t, "put the copy in its place", os.Rename(path+".copy", path))
	}},
	shell.Stale: {script: `sqlite3 "$db/root.db" 'SELECT i FROM kept'`, before: func(_ *testing.T, w databaseWorld) {
		w.reg.Roots[0].Authority = "two"
	}},
	// More unread files than one statement reads inline waits on the background
	// reader and stops with filling when the statement deadline expires first.
	shell.Filling: {script: `sqlite3 "$db/root.db" 'SELECT count(*) FROM calls'`, before: func(t *testing.T, w databaseWorld) {
		for i := range 135 {
			name := fmt.Sprintf("fill_%03d.go", i)
			body := fmt.Sprintf("package src\nfunc Fill%03d() {}\n", i)
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(w.f.Dir, name), []byte(body), 0600))
		}
		held := &heldFillExtractor{
			DeclarationExtractor: projectsource.DefaultDeclarationExtractor(),
			reached:              make(chan struct{}),
			resume:               make(chan struct{}),
		}
		release := sync.OnceFunc(func() { close(held.resume) })
		t.Cleanup(release)
		sourcecatalog.Process().Trees.FillFacts(t.Context(), sourcecatalog.DeclarationQuery{
			ProjectID: testdbseed.DefaultProjectID,
			Root:      sourcecatalog.Root{ID: "r1", Path: w.f.Dir},
			Scope:     sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
			Extractor: held,
		}, declindex.FactQuery{})
		testutil.AwaitClosed(t, "background fill running", held.reached)
	}},
}

// writeRecords lets the program write the bench's records. unread is why the
// host cannot read the call's access at the commit, if it cannot.
func writeRecords(w databaseWorld, bench *recordcommitstest.Bench, unread error) {
	profile := w.f.defaultProfile
	profile.Records = []recordrelations.Kind{"session", "root", "coordination", "sandbox"}
	profile.RecordWriteOperations = recordcommitstest.Operations()
	w.f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	configure := w.f.Configure
	w.f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RecordReaders = bench.Readers()
	}
	w.f.Host.Executor.Records.SetWrites(toolexecution.RecordWrites{
		Store: bench.Store, Relations: recordcommitstest.Relations(), Profiles: w.f.Boundary,
		Rules:   recordcommitstest.NoRules,
		Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) { return tc, unread },
	})
}

// busyRoot is a root whose writer has not finished.
type busyRoot struct{}

func (busyRoot) HoldRoot(context.Context, string, string) (recordcommits.HeldRoot, error) {
	return nil, recordcommits.ErrRootBusy
}

type heldFillExtractor struct {
	declindex.DeclarationExtractor
	once    sync.Once
	reached chan struct{}
	resume  chan struct{}
}

func (e *heldFillExtractor) ExtractDeclarations(ctx context.Context, path string, content []byte) declindex.DeclarationExtraction {
	e.once.Do(func() { close(e.reached) })
	select {
	case <-e.resume:
	case <-ctx.Done():
	}
	return e.DeclarationExtractor.ExtractDeclarations(ctx, path, content)
}

// Each reason a stop can give comes out of a real program, and the policy it
// reaches explains it to the model.
func TestEveryDatabaseStopReasonHasARealProducer(t *testing.T) {
	for _, kind := range slices.Concat(shell.ErrorKindStoppedValues(), shell.ErrorKindStateUnverifiedValues()) {
		if kind == shell.Uncertain {
			t.Run(string(kind), uncertainPublication)
			continue
		}
		t.Run(string(kind), func(t *testing.T) {
			producer, ok := databaseStopProducers[kind]
			if !ok {
				t.Fatal("no program makes the host give this reason")
			}
			f := newComposedProgramFixture(t)
			testutil.FailErr(t, "source with an unresolved call", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ elsewhere.Callee() }\n"), 0600))
			w := databaseWorld{
				f:   f,
				dir: filepath.Join(t.TempDir(), "private", "session"),
				reg: &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}},
			}
			testutil.FailErr(t, "storage", os.MkdirAll(w.dir, 0700))
			d := workspace.NewDirectory(w.dir, nil)
			defer d.Close()
			frame, err := d.Capture(t.Context(), w.reg, w.reg.Scope)
			testutil.FailErr(t, "bind", err)
			f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }
			f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
			installDatabaseRecoveryPlane(t, f, nil)
			if seed := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE kept(i UNIQUE); INSERT INTO kept VALUES(1)'`); seed.Status != 0 || seed.Refusal != nil {
				t.Fatalf("seed %+v refusal=%+v", seed, seed.Refusal)
			}
			if producer.before != nil {
				producer.before(t, w)
			}
			out := callComposedProgram(t, f, producer.script)
			if out.Refusal == nil || out.Refusal.Feedback == "" || out.Refusal.DeliveryFailure != nil || out.Refusal.Details["database_reason"] != string(kind) {
				t.Fatalf("outcome=%+v rejection=%+v", out, out.Refusal)
			}
		})
	}
}

const uncertainPublicationChildEnv = "PW_TOOLHOST_UNCERTAIN_PUBLICATION_CONFIRM"

// A commit that fails while SQLite writes the database file leaves the saved
// state unverified. The real producer must report it as a visible stop with no
// recovery step, keep the earlier saved rows and expose none of the failed
// unit. Only a disposable child process gets the file size limit that makes
// the operating system refuse the commit's growth.
func uncertainPublication(t *testing.T) {
	confirm := os.Getenv(uncertainPublicationChildEnv)
	if confirm == "" {
		self, err := os.Executable()
		testutil.FailErr(t, "test binary", err)
		confirm = filepath.Join(t.TempDir(), "confirmed")
		child := exec.CommandContext(t.Context(), self, "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$", "-test.v")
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
	if out.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || out.Refusal.Details["database_reason"] != string(shell.Uncertain) || out.Refusal.Details["database_commits"] != float64(0) {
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

func TestRecordsFilterRequiredFacts(t *testing.T) {
	seen := 0
	catalog, err := recordrelations.Load()
	contractcheck.FailErr(t, "recordrelations.Load failed", err)
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		for _, q := range rel.Pins() {
			seen++
			cause := projectpaths.DatabaseStop(shell.RecordsFilterRequired, &shell.StatementError{Index: 2, Err: &recordrelations.FilterRequiredError{Relation: rel.Name, Column: q.Column}}, shell.Result{})
			if cause.Code != policycode.CommandRecordsFilterRequired || cause.Data["database_relation"] != string(rel.Name) ||
				cause.Data["records_required"] != q.Column || cause.Data["records_example"] != rel.Example() {
				t.Errorf("%s.%s: %s %v", rel.Name, q.Column, cause.Code, cause.Data)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no relation requires a value")
	}
}

func TestRecordsStopRecoveryTargetsAndPostCommitSafety(t *testing.T) {
	if !shell.RecordsReadOnly.IsRecoverySafe() || !shell.RecordsFilterRequired.IsRecoverySafe() {
		t.Fatal("record stops must be recovery-safe after earlier commits")
	}
	if shell.ReadOnly.IsRecoverySafe() || shell.UnknownObject.IsRecoverySafe() {
		t.Fatal("control failed: non-record stops must not be recovery-safe after earlier commits")
	}
	for reason, refused := range map[shell.ErrorKind]error{
		shell.PlanInvalid:       &recordrelations.RequestInvalidError{Table: "workers", Reason: "check_immutable"},
		shell.DatabaseHostOwned: &recordrelations.HostOwnedError{Table: "workers", Column: "round"},
	} {
		if rel, ok := shell.RecoveryTarget(reason, refused); !ok || rel != "workers" {
			t.Fatalf("%s names relation %q, %t", reason, rel, ok)
		}
	}
	if rel, ok := shell.RecoveryTarget(shell.RecordsReadOnly, nil); !ok || rel != "" {
		t.Fatalf("RecordsReadOnly RecoveryTarget = (%q, %v), want (\"\", true)", rel, ok)
	}
	err := &shell.StatementError{Index: 1, Err: &recordrelations.FilterRequiredError{Relation: "observation_lines", Column: "handle_id"}}
	if rel, ok := shell.RecoveryTarget(shell.RecordsFilterRequired, err); !ok || rel != "observation_lines" {
		t.Fatalf("RecordsFilterRequired RecoveryTarget = (%q, %v), want (\"observation_lines\", true)", rel, ok)
	}
}

// Delivering the same original COMMAND_RECORDS_READ_ONLY rejection after
// narrowing to Ask mode, a read-only profile or revoked authority must emit no
// writable roots and no omitted count.
func TestRecordsReadOnlyNarrowingDropsWritableRoots(t *testing.T) {
	ctx := t.Context()
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	plane := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "ro effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "writable", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()},
		{ID: "readonly", Tools: map[string]bool{"command": true}, CommandEffects: roEffects},
	})

	const omitted = 7
	roots := []workspace.Root{{ID: "ro", Label: "records", Variable: "records", Authority: "one", Visible: true, ReadOnly: true}}
	var wantRoots []string
	for i := range toolrejection.DatabaseVisibleCap + omitted {
		id := fmt.Sprintf("w%d", i)
		roots = append(roots, workspace.Root{ID: id, Label: id, Variable: id, Authority: "one", Visible: true})
		if i < toolrejection.DatabaseVisibleCap {
			wantRoots = append(wantRoots, recordrelations.QuotedOperand("db", id+".db"))
		}
	}
	scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
	reg := &databaseRegistry{workspace.Inventory{Scope: scope, Roots: roots}}
	dir := filepath.Join(t.TempDir(), "private")
	testutil.FailErr(t, "private dir", os.MkdirAll(dir, 0o700))
	d := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, scope)
	testutil.FailErr(t, "capture", err)
	recordsEntry, err := frame.Lookup("records.db")
	testutil.FailErr(t, "lookup records", err)

	var tc tools.ToolContext
	tc.Identity.SessionID = "s1"
	tc.Identity.Agent = "writable"
	tc.Host.Databases = frame

	// One original rejection created in Agent mode with stale roots planted.
	orig := projectpaths.DatabaseStop(shell.RecordsReadOnly, &shell.StatementError{Index: 1, Err: nil}, shell.Result{Status: 1})
	orig.Data["database_roots"] = []string{"@db/hidden-label.db"}
	orig.Data["database_roots_more"] = 13
	orig.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, &recordsEntry, "")

	cmdReach := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{
		"command": {"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}).WithProgramTable(
		promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "session": true}}),
	)

	deliver := func(mode, profile string) string {
		t.Helper()
		dctx := curationctx.WithSession(ctx, curationctx.Session{SessionID: "s1", Mode: mode})
		dctx = toolreach.WithRequest(dctx, cmdReach)
		rErr := plane.RejectObservation(dctx, "command", profile, map[string]any{"command": `sqlite3 "$db/records.db" 'DELETE FROM messages'`}, orig)
		ref, ok := guidance.RefusalFromError(rErr)
		if !ok || ref == nil {
			t.Fatalf("mode=%s profile=%s: expected refusal, got %v", mode, profile, rErr)
		}
		return ref.Body
	}

	assertNoWritableRoots := func(label, body string) {
		t.Helper()
		for _, op := range wantRoots {
			if strings.Contains(body, op) {
				t.Fatalf("%s rendered leaked writable root %s: %s", label, op, body)
			}
		}
	}

	// 1. Original writable Agent recipient resolves exact capped roots in order
	// and exact omitted count, and renders them without stale planted roots.
	facts, ok := orig.DatabaseRecovery(ctx, "s1", "writable")
	if !ok || !slices.Equal(facts.Roots, wantRoots) || facts.RootsMore != omitted || facts.Writable {
		t.Fatalf("writable agent recovery facts: ok=%v roots=%v (want %v) more=%d (want %d) writable=%v", ok, facts.Roots, wantRoots, facts.RootsMore, omitted, facts.Writable)
	}
	agentBody := deliver("agent", "writable")
	lastPos := -1
	for _, op := range wantRoots {
		pos := strings.Index(agentBody, op)
		if pos <= lastPos {
			t.Fatalf("writable agent body missing or out-of-order operand %s: %s", op, agentBody)
		}
		lastPos = pos
	}
	if strings.Contains(agentBody, "hidden-label") {
		t.Fatalf("stale database_roots survived scrub: %s", agentBody)
	}

	// 2. Narrowed to Ask mode (same original rejection): no writable roots rendered.
	assertNoWritableRoots("narrowed Ask", deliver("ask", "writable"))

	// 3. Narrowed to read-only profile (same original rejection): no writable roots or omitted count.
	roFacts, ok := orig.DatabaseRecovery(ctx, "s1", "readonly")
	if ok && (len(roFacts.Roots) != 0 || roFacts.RootsMore != 0 || roFacts.Save) {
		t.Fatalf("readonly recovery facts leaked: ok=%v roots=%v more=%d save=%v", ok, roFacts.Roots, roFacts.RootsMore, roFacts.Save)
	}
	assertNoWritableRoots("narrowed read-only", deliver("agent", "readonly"))

	// 4. Narrowed to revoked authority (roots detached): no writable roots or omitted count.
	reg.Roots = nil
	revFacts, ok := orig.DatabaseRecovery(ctx, "s1", "writable")
	if ok && (len(revFacts.Roots) != 0 || revFacts.RootsMore != 0) {
		t.Fatalf("revoked recovery facts leaked: %+v", revFacts)
	}
	assertNoWritableRoots("revoked authority", deliver("agent", "writable"))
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
	if out.UncertainEffects != 1 || out.Refusal == nil || out.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() || out.Refusal.Details["database_reason"] != string(shell.Uncertain) {
		t.Fatalf("outcome %+v, refusal %+v", out, out.Refusal)
	}
}
