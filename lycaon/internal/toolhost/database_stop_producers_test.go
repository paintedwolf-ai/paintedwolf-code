//go:build linux || darwin

package toolhost

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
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
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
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
	if stale.Refusal.Code != DatabaseStateUnverifiedCode || stale.CompletedEffects != 0 || stale.Refusal.Details["database_stale"] != true {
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
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), new(observedDatabaseGate)))
	observations := installDatabaseRecoveryPlane(t, f, nil)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)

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
	if out.Refusal.Code != DatabaseStateUnverifiedCode || out.Refusal.Details["database_uncertain"] != true || out.Refusal.Details["database_commits"] != float64(0) {
		t.Fatalf("failed commit stop %s details=%v", out.Refusal.Code, out.Refusal.Details)
	}
	if got := guidance.UiVisibilityForCode(hints, out.Refusal.Code); got != api.ToolResultUiVisibilityNormal {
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
	if len(observations) > 1 || code == DatabaseStoppedCode && len(observations) != 1 {
		t.Fatalf("%s: resolved next steps %v", code, observations)
	}
	for _, steps := range observations {
		if steps.Err != nil || len(steps.Calls) != 0 {
			t.Fatalf("%s: recovery offered after effects or unverified state: %+v", code, steps)
		}
	}
}

// Every relation that requires a value stops with its own code, the value it
// lacked and the example its catalog entry builds.
func TestRecordsFilterRequiredFacts(t *testing.T) {
	seen := 0
	catalog, err := recordrelations.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		for _, q := range rel.Requires {
			seen++
			cause := DatabaseStop(shell.RecordsFilterRequired, &shell.StatementError{Index: 2, Err: &recordrelations.FilterRequiredError{Relation: rel.Name, Column: q.Column}}, shell.Result{})
			if cause.Code != "COMMAND_RECORDS_FILTER_REQUIRED" || cause.Data["database_relation"] != string(rel.Name) ||
				cause.Data["records_required"] != q.Column || cause.Data["records_example"] != rel.Example() || cause.Data["database_statement"] != int64(2) {
				t.Errorf("%s.%s: %s %v", rel.Name, q.Column, cause.Code, cause.Data)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no relation requires a value")
	}
}

func TestRecordsStopRecoveryTargetsAndPostCommitSafety(t *testing.T) {
	if !shell.RecordsReadOnly.RecoverySafeAfterCommit() || !shell.RecordsFilterRequired.RecoverySafeAfterCommit() {
		t.Fatal("record stops must be recovery-safe after earlier commits")
	}
	if shell.ReadOnly.RecoverySafeAfterCommit() || shell.UnknownObject.RecoverySafeAfterCommit() {
		t.Fatal("control failed: non-record stops must not be recovery-safe after earlier commits")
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
			wantRoots = append(wantRoots, workspace.QuotedOperand("db", id+".db"))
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
	orig := DatabaseStop(shell.RecordsReadOnly, &shell.StatementError{Index: 1, Err: nil}, shell.Result{Status: 1})
	orig.Data["database_roots"] = []string{"@db/hidden-label.db"}
	orig.Data["database_roots_more"] = 13
	orig.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, &recordsEntry, "")

	cmdReach := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{
		"command": {"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}).WithProgramTable(
		toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "session": true}}),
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

func TestDatabaseStopRecordsNotAvailable(t *testing.T) {
	err := &shell.StatementError{
		Index: 2,
		Err: &recordrelations.NotAvailableError{
			Relation: recordrelations.Observations,
			Kind:     recordrelations.SessionKind,
			Scope:    "project",
			Reader:   "coordinator",
			Reason:   "scope_widening",
		},
	}
	stop := DatabaseStop(shell.RecordsNotAvailable, err, shell.Result{})
	if stop.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_NOT_AVAILABLE", stop.Code)
	}
	if stop.Data["database_relation"] != "observations" ||
		stop.Data["records_kind"] != "session" ||
		stop.Data["records_reader"] != "coordinator" ||
		stop.Data["records_scope"] != "project" ||
		stop.Data["database_statement"] != int64(2) {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
	}
	if got := databaseGuestRefusal(err); got != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_NOT_AVAILABLE", got)
	}
}

func TestDatabaseStopRecordsCopyRefused(t *testing.T) {
	cause := &shell.StatementError{
		Index: 2,
		Err: &shell.CopyRefusedError{
			Relations: []string{"messages", "observations"},
			Target:    "notes",
		},
	}
	stop := DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
	if stop.Code != "COMMAND_RECORDS_COPY_REFUSED" {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_COPY_REFUSED", stop.Code)
	}
	gotRels, _ := stop.Data["records_read"].([]string)
	if !slices.Equal(gotRels, []string{"messages", "observations"}) {
		t.Fatalf("records_read = %v, want [messages observations]", stop.Data["records_read"])
	}
	if stop.Data["records_save_target"] != "notes" {
		t.Fatalf("records_save_target = %v, want notes", stop.Data["records_save_target"])
	}
	if got := databaseGuestRefusal(cause); got != "COMMAND_RECORDS_COPY_REFUSED" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_COPY_REFUSED", got)
	}
}

func TestDatabaseStopRecordRequestRefusals(t *testing.T) {
	hoErr := &recordrelations.HostOwnedError{Table: "plan", Column: "id"}
	if hoErr.Error() == "" {
		t.Fatal("empty HostOwnedError.Error()")
	}
	rej := DatabaseStop(shell.DatabaseHostOwned, hoErr, shell.Result{})
	if rej.Code != "COMMAND_DATABASE_HOST_OWNED" {
		t.Fatalf("Code=%q, want COMMAND_DATABASE_HOST_OWNED", rej.Code)
	}
	if rej.Data["database_relation"] != "plan" || rej.Data["database_column"] != "id" {
		t.Fatalf("Data=%v, want database_relation=plan database_column=id", rej.Data)
	}

	invErr := &recordrelations.RequestInvalidError{Table: "plan_checks", Reason: "schema_protected", RowID: "r-1", Trigger: "bad_trig"}
	if invErr.Error() == "" || (&recordrelations.RequestInvalidError{Table: "plan", Reason: "too_many_rows", RowID: "p49"}).Error() == "" || (&recordrelations.RequestInvalidError{Table: "plan", Reason: "no_open_item"}).Error() == "" || (&recordrelations.RequestInvalidError{Reason: "name_reserved"}).Error() == "" {
		t.Fatal("empty RequestInvalidError.Error()")
	}
	rej2 := DatabaseStop(shell.PlanInvalid, invErr, shell.Result{})
	if rej2.Code != "COMMAND_PLAN_INVALID" {
		t.Fatalf("Code=%q, want COMMAND_PLAN_INVALID", rej2.Code)
	}
	if rej2.Data["database_relation"] != "plan_checks" || rej2.Data["plan_reason"] != "schema_protected" || rej2.Data["plan_row_id"] != "r-1" || rej2.Data["database_trigger"] != "bad_trig" {
		t.Fatalf("Data=%v, want full plan refusal fields", rej2.Data)
	}
}
