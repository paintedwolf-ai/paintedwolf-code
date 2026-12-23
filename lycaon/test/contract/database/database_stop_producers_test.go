//go:build linux || darwin

package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolhost"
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
	if prefix.Refusal.Code != toolhost.DatabaseStoppedCode || prefix.CompletedEffects != 1 || prefix.Refusal.Details["database_commits"] != float64(1) {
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
	if stale.Refusal.Code != toolhost.DatabaseStateUnverifiedCode || stale.CompletedEffects != 0 || stale.Refusal.Details["database_stale"] != true {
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
	if out.Refusal.Code != toolhost.DatabaseStateUnverifiedCode || out.Refusal.Details["database_uncertain"] != true || out.Refusal.Details["database_commits"] != float64(0) {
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
	if len(observations) > 1 || code == toolhost.DatabaseStoppedCode && len(observations) != 1 {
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

func TestDatabaseBrokerFailClosedRuleGateAndConcreteType(t *testing.T) {
	ctx := t.Context()
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	mem, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	budget := projectpaths.DatabaseBudget{Memory: mem}
	parser := sourceparse.New()

	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p", SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}},
	}

	// 1. Missing boundary, missing approval gate, or unknown profile fails closed (never returns undecorated broker).
	if _, err := databaseBroker(ctx, baseTC, nil, nil, mem, frame, parser, budget, "exec-1", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("nil boundary err = %v, want ErrUnavailable", err)
	}
	if _, err := databaseBroker(ctx, baseTC, f.Boundary, nil, mem, frame, parser, budget, "exec-1b", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("nil approval gate err = %v, want ErrUnavailable", err)
	}
	emptyGateTC := baseTC
	emptyGateTC.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	if _, err := databaseBroker(ctx, emptyGateTC, f.Boundary, nil, mem, frame, parser, budget, "exec-1c", false); err != nil {
		t.Fatalf("explicitly empty approval gate err = %v, want nil", err)
	}
	unknownTC := emptyGateTC
	unknownTC.Identity.Agent = "nonexistent-profile"
	if _, err := databaseBroker(ctx, unknownTC, f.Boundary, nil, mem, frame, parser, budget, "exec-2", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("unknown profile err = %v, want ErrUnavailable", err)
	}

	// 2. Real RuleApprovalGate with records deny (sandbox) and ask (review).
	rulesPath := filepath.Join(t.TempDir(), "approvals.yaml")
	rulesYAML := "rules:\n  - category: records\n    pattern: sandbox\n    effect: deny\n  - category: records\n    pattern: review\n    effect: ask\n"
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(rulesPath, []byte(rulesYAML), 0o600))
	store, err := settings.NewApprovalStoreAt(rulesPath)
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	tc := baseTC
	tc.Host.RecordsApprovalGate = gate
	var askPrompts atomic.Int32
	tc.Host.RecordsAdmitAsk = func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
		if slices.Equal(kinds, []recordrelations.Kind{recordrelations.ReviewKind}) {
			askPrompts.Add(1)
			return nil
		}
		return errors.New("unexpected ask kinds")
	}

	broker, err := databaseBroker(ctx, tc, f.Boundary, nil, mem, frame, parser, budget, "exec-3", false)
	testutil.FailErr(t, "databaseBroker with RuleApprovalGate", err)

	// Preserves concrete *workspace.broker type (does not strip optional interfaces such as Stager).
	rawBroker, err := frame.StoredBroker(projectpaths.DatabaseDir(tc), false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return nil, nil, workspace.ErrUnavailable
	})
	testutil.FailErr(t, "raw StoredBroker", err)
	if reflect.TypeOf(broker) != reflect.TypeOf(rawBroker) {
		t.Fatalf("broker concrete type = %T, want %T (wrapper stripped concrete broker interfaces)", broker, rawBroker)
	}

	lease, err := broker.Open(ctx, filepath.Join(projectpaths.DatabaseDir(tc), workspace.RecordsName), true)
	testutil.FailErr(t, "open records lease", err)
	defer func() { _ = lease.Close() }()
	if lease.Reach == nil {
		t.Fatal("records lease missing Reach")
	}
	if allowed, _ := lease.Reach.CanReadObject("processes", false); allowed {
		t.Fatal("sandbox deny rule did not withhold processes")
	}
	if !lease.Reach.NeedsApproval(recordrelations.ReviewKind) {
		t.Fatal("review ask rule not wired into Reach.AskKinds")
	}
	if err := lease.Reach.CheckAsk(ctx, recordrelations.ReviewKind, recordrelations.ReviewRuns); err != nil {
		t.Fatalf("approved ask failed: %v", err)
	}
	if askPrompts.Load() != 1 {
		t.Fatalf("ask prompts = %d, want 1", askPrompts.Load())
	}
}

func TestDatabaseBrokerTopologyBindingAndWorkerIsolation(t *testing.T) {
	// Worker WITHOUT a branch root must still be classified IsWorker=true with
	// authoritative SessionID, WorkerID, LegID, SandboxID, and ReviewAssignments.
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:       "p",
			SessionID:       "sess-w1",
			WorkerJobID:     "job-w1",
			WorkerLegID:     "leg-w1",
			ParentSessionID: "sess-root",
		},
		Host:   tools.InvocationHost{SandboxID: "sandbox-w1", SessionScratchDir: "/tmp/scratch-not-sandbox", ReviewAssignments: map[string]bool{"rev-1": true}},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: "/tmp/r1"}}},
	}
	top := buildRecordsTopology(tc)
	if !top.IsWorker || top.SessionID != "sess-w1" || top.WorkerID != "job-w1" || top.LegID != "leg-w1" || top.SandboxID != "sandbox-w1" || !top.ReviewAssignments["rev-1"] {
		t.Fatalf("worker without branch root topology = %+v", top)
	}
	// A scratch path or branch alone must never fabricate worker, leg, or sandbox identities.
	plainRoot := buildRecordsTopology(tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-plain"},
		Host:     tools.InvocationHost{SessionScratchDir: "/tmp/scratch-only"},
		Source:   tools.InvocationSource{ProjectSourceBranch: "branch-only"},
	})
	if plainRoot.IsWorker || plainRoot.LegID != "" || plainRoot.SandboxID != "" || plainRoot.WorkerID != "" {
		t.Fatalf("non-authoritative fields fabricated topology = %+v", plainRoot)
	}
	reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: top}
	obsMeta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	makeObs := func(h, sid, wid, leg string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = h
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		return row
	}
	rows := [][]any{
		makeObs("h-self", "sess-w1", "job-w1", "leg-w1"),
		makeObs("h-sibling", "sess-w2", "job-w2", "leg-w2"),
		makeObs("h-unrelated", "sess-other", "job-other", "leg-other"),
	}
	if got := reach.FilterRows(recordrelations.Observations, rows, ""); len(got) != 1 || got[0][0] != "h-self" {
		t.Fatalf("worker isolation filtered = %v, want only h-self", got)
	}
	// Root session binds paired ChildWorkerSessions, excludes swapped siblings
	// within its visible subtree as well as unrelated sessions, and keeps SandboxID empty.
	rootTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-root"},
		Host: tools.InvocationHost{
			ChildWorkerSessions: map[string]string{
				"job-w1": "sess-w1",
				"job-w2": "sess-w2",
			},
		},
	}
	rootTop := buildRecordsTopology(rootTC)
	if rootTop.SandboxID != "" {
		t.Fatalf("local root SandboxID = %q, want empty", rootTop.SandboxID)
	}
	rootReach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: rootTop}
	swappedRows := append(slices.Clone(rows), makeObs("h-swapped", "sess-w1", "job-w2", "leg-w1"))
	if got := rootReach.FilterRows(recordrelations.Observations, swappedRows, ""); len(got) != 2 || got[0][0] != "h-self" || got[1][0] != "h-sibling" {
		t.Fatalf("root lineage filtered = %v, want [h-self h-sibling] (swapped sibling and unrelated excluded)", got)
	}
}

func TestRecordsCommandScopeRealDispatcher(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	// Genuine host-bound installed skill directory (not named "skills", bound in Files.ReadRoots).
	installedSkillDir := filepath.Join(t.TempDir(), "host-installed-guide")
	testutil.FailErr(t, "mkdir installed skill", os.MkdirAll(installedSkillDir, 0o700))
	installedSkillFile := filepath.Join(installedSkillDir, "SKILL.md")
	testutil.FailErr(t, "write installed skill", os.WriteFile(installedSkillFile, []byte("line-one\nline-two\n"), 0o600))

	// Ordinary attached project root bearing the "skills" label/variable, NOT host-bound in Files.ReadRoots.
	fakeSkillsDir := t.TempDir()
	fakeDemoDir := filepath.Join(fakeSkillsDir, "demo")
	testutil.FailErr(t, "mkdir fake skills root", os.MkdirAll(fakeDemoDir, 0o700))
	testutil.FailErr(t, "write fake skill", os.WriteFile(filepath.Join(fakeDemoDir, "SKILL.md"), []byte("fake-skill-secret\n"), 0o600))
	testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(f.Dir, "outside.txt"), []byte("secret-outside\n"), 0o600))

	recordsProfile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "read": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        []recordrelations.Kind{recordrelations.SessionKind, recordrelations.RootKind, recordrelations.CoordinationKind, recordrelations.ReviewKind},
		CommandScope:   recordrelations.CommandScopeRecords,
		RootRelations:  []string{"scans"},
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{recordsProfile} })
	defer f.Boundary.SetProfileSource(nil)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Host.Databases = frame
		tc.Files.ReadRoots = []string{installedSkillDir}
		tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "fake-skills-root", Label: "skills", Variable: "skills", Path: fakeSkillsDir})
	}

	// Allowed forms under command_scope: records through the real dispatcher:
	// genuine host-bound skill works regardless of display label/path spelling.
	for _, tc := range []struct {
		script string
		want   string
	}{
		{`cat "` + installedSkillFile + `"`, "line-one\nline-two\n"},
		{`cat < "` + installedSkillFile + `"`, "line-one\nline-two\n"},
		{`head -n 1 "` + installedSkillFile + `"`, "line-one\n"},
		{`sed -n '1p' "` + installedSkillFile + `"`, "line-one\n"},
		{`sed -n -e '1p' "` + installedSkillFile + `"`, "line-one\n"},
		{`sqlite3 "$db/records.db" 'SELECT 1'`, "1\n"},
	} {
		got := callComposedProgram(t, f, tc.script)
		if got.Status != 0 || got.Stdout != tc.want {
			t.Fatalf("allowed records-scope %q: status=%d stdout=%q stderr=%q refusal=%+v", tc.script, got.Status, got.Stdout, got.Stderr, got.Refusal)
		}
	}
	if got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" 'SELECT COUNT(*) FROM scan_runs'`); got.Refusal != nil && got.Refusal.Code == "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("allowed root_relations scan_runs query withheld: status=%d refusal=%+v", got.Status, got.Refusal)
	}

	// Refused forms: ordinary attached root bearing the "skills" label (including input redirect),
	// non-skill operands (including sed -n -e and cat -n), script-driven reads/writes,
	// redirects, forbidden commands, and root source tables outside root_relations.
	for _, script := range []string{
		`cat "$skills/demo/SKILL.md"`,
		`cat < "$skills/demo/SKILL.md"`,
		`sed -n -e 1p outside.txt`,
		`cat -n outside.txt "` + installedSkillFile + `"`,
		`sed -n 'r outside.txt' "` + installedSkillFile + `"`,
		`sed -n 'w out.txt' "` + installedSkillFile + `"`,
		`sed -i 's/line/LINE/' "` + installedSkillFile + `"`,
		`sed '1p' "` + installedSkillFile + `"`,
		`cat < outside.txt`,
		`cat "` + installedSkillFile + `" > out.txt`,
		`ls .`,
		`sqlite3 -readonly "$db/root.db" 'SELECT COUNT(*) FROM files'`,
		`sqlite3 -readonly "$db/root.db" 'SELECT * FROM definitions'`,
	} {
		got := callComposedProgram(t, f, script)
		if got.Status == 0 || got.CompletedEffects != 0 || strings.Contains(got.Stdout, "secret-outside") || strings.Contains(got.Stdout, "fake-skill-secret") {
			t.Fatalf("forbidden records-scope %q succeeded or leaked: status=%d effects=%d stdout=%q refusal=%+v", script, got.Status, got.CompletedEffects, got.Stdout, got.Refusal)
		}
		if got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
			t.Fatalf("forbidden records-scope %q refusal = %+v, want COMMAND_RECORDS_NOT_AVAILABLE", script, got.Refusal)
		}
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE nope(x)'`); got.Status == 0 || got.CompletedEffects != 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_DATABASE_STOPPED" || got.Refusal.Details["database_kind"] != string(shell.ReadOnly) {
		t.Fatalf("root write under records-scope: status=%d effects=%d refusal=%+v", got.Status, got.CompletedEffects, got.Refusal)
	}
}

type recordsTestCheckpointMgr struct {
	hitl.CheckpointManager
	approve atomic.Bool
	cards   atomic.Int32
	lastSub string
}

func (m *recordsTestCheckpointMgr) checkpointResponse() *hitl.CheckpointResponse {
	if m.approve.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: "cp-records-1",
			Status:       hitl.DecisionStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true, OptionID: "approve_records_once"},
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-records-1",
		Status:       hitl.DecisionStatusRejected,
		Result:       &hitl.DecisionResult{Approved: false},
	}
}

func (m *recordsTestCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.cards.Add(1)
	if req.ApprovalPlan != nil {
		var labels []string
		for _, target := range req.ApprovalPlan.Subject.Targets {
			labels = append(labels, target.Label)
		}
		m.lastSub = strings.Join(labels, ",")
	}
	return m.checkpointResponse(), nil
}

func (m *recordsTestCheckpointMgr) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return m.checkpointResponse(), nil
}

func (m *recordsTestCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *recordsTestCheckpointMgr) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func TestRecordsRuleGateCommandAndGuestEnforcement(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	profile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        slices.Clone(recordrelations.Kinds),
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)

	rulesPath := filepath.Join(t.TempDir(), "approvals.yaml")
	rulesYAML := "rules:\n  - category: records\n    pattern: sandbox\n    effect: deny\n  - category: records\n    pattern: review\n    effect: ask\n  - category: records\n    pattern: coordination\n    effect: ask\n"
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(rulesPath, []byte(rulesYAML), 0o600))
	store, err := settings.NewApprovalStoreAt(rulesPath)
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Host.Databases = frame
		tc.Host.RecordsApprovalGate = gate
	}

	// Command route: sandbox denied by RuleApprovalGate.
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM processes'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("sandbox deny in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	// Command route: review ask fails closed when CheckpointManager is unwired.
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("review ask with unwired checkpoint manager: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	// Wire real production CheckpointManager review path onto Executor.Approvals.
	cpMgr := &recordsTestCheckpointMgr{}
	f.Runtime.Executor.Approvals.SetCheckpointManager(t.Context(), cpMgr, gate)

	// Ordinary non-ask read produces zero checkpoint cards.
	beforeOrdinary := cpMgr.cards.Load()
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT 1'`); got.Status != 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("ordinary read prompted or failed: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	// Unreachable demand after .quit, invalid dot commands, malformed metadata, or past MaxStatements
	// produces zero checkpoint cards through the real command route.
	if got := callComposedProgram(t, f, "sqlite3 \"$db/records.db\" '.quit\nSELECT COUNT(*) FROM review_runs'"); got.Status != 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("unreachable after .quit prompted or failed: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, "sqlite3 \"$db/records.db\" '.headers invalid\nSELECT COUNT(*) FROM review_runs'"); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("invalid dot command before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT name FROM sqlite_schema JOIN review_runs; SELECT COUNT(*) FROM workers'`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("malformed metadata before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'DETACH main; SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("reserved alias DETACH main before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" "ATTACH 'peer.db'; SELECT COUNT(*) FROM review_runs"`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("malformed ATTACH before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	overLimitSQL := strings.Repeat("SELECT 1;", shell.MaxStatements) + "SELECT COUNT(*) FROM review_runs;"
	if got := callComposedProgram(t, f, fmt.Sprintf("sqlite3 \"$db/records.db\" '%s'", overLimitSQL)); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("statement 129 ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}

	// Sequential SQL statements in one command call combine demand into ONE card (denied, then approved).
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs; SELECT COUNT(*) FROM workers'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("sequential ask denied in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	if cpMgr.cards.Load() != 1 || cpMgr.lastSub != "coordination,review" {
		t.Fatalf("sequential denied cards=%d subject=%q, want 1 and coordination,review", cpMgr.cards.Load(), cpMgr.lastSub)
	}

	// Sequential SQL statements approved: ONE card covering both kinds, clears authority gate.
	cpMgr.approve.Store(true)
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs; SELECT COUNT(*) FROM workers'`); cpMgr.cards.Load() != 2 || cpMgr.lastSub != "coordination,review" || (got.Refusal != nil && got.Refusal.Code == "COMMAND_RECORDS_NOT_AVAILABLE") {
		t.Fatalf("sequential ask approved in command: cards=%d subject=%q refusal=%+v", cpMgr.cards.Load(), cpMgr.lastSub, got.Refusal)
	}
	// Approval must NOT persist into the next invocation: a fresh call re-evaluates and denies.
	cpMgr.approve.Store(false)
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" || cpMgr.cards.Load() != 3 {
		t.Fatalf("next invocation must not inherit prior call approval: status=%d cards=%d refusal=%+v", got.Status, cpMgr.cards.Load(), got.Refusal)
	}

	// Revoking session kind in profile immediately withholds observations.
	profile.Records = []recordrelations.Kind{recordrelations.RootKind}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM observations'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("revoked session kind in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	profile.Records = slices.Clone(recordrelations.Kinds)

	// Guest Python route: RuleApprovalGate sandbox deny and strict one-decision-per-call ask enforcement.
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		return
	}
	testutil.FailErr(t, "discover portable python", err)
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "portable python service", err)
	defer func() { testutil.FailErr(t, "close portable python", py.Close(t.Context())) }()
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	guestCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs))
	runner := &portablePythonRunner{boundary: f.Boundary, approvalGate: gate}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	guestDeny := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    con.execute("SELECT COUNT(*) FROM processes").fetchone()
`
	raw, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestDeny}, runner.Run)
	testutil.FailErr(t, "invoke python guest deny", err)
	var pyOut portablepython.ToolResponse
	testutil.FailErr(t, "decode python guest deny", json.Unmarshal([]byte(raw), &pyOut))
	if pyOut.ExitCode == 0 || pyOut.Workspace.Requests == 0 {
		t.Fatalf("sandbox deny in python guest did not fail via records broker: %s", raw)
	}

	// Dynamic guest call 1: denied first ask caught in try/except, then second ask kind refuses WITHOUT re-prompting.
	cpMgr.approve.Store(false)
	beforeGuestDenied := cpMgr.cards.Load()
	guestCaughtDeny := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    try:
        con.execute("SELECT COUNT(*) FROM review_runs").fetchone()
        raise AssertionError("review_runs unexpectedly succeeded")
    except sqlite3.Error:
        pass
    con.execute("SELECT COUNT(*) FROM workers").fetchone()
`
	rawDeny, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestCaughtDeny}, runner.Run)
	testutil.FailErr(t, "invoke python guest caught deny", err)
	var pyDenyOut portablepython.ToolResponse
	testutil.FailErr(t, "decode python guest caught deny", json.Unmarshal([]byte(rawDeny), &pyDenyOut))
	if pyDenyOut.ExitCode == 0 || cpMgr.cards.Load() != beforeGuestDenied+1 {
		t.Fatalf("caught deny follow-up in python guest: exit=%d cards=%d (want %d) raw=%s", pyDenyOut.ExitCode, cpMgr.cards.Load(), beforeGuestDenied+1, rawDeny)
	}

	// Dynamic guest call 2: approved first ask (review) covers only review; unreviewed second ask (coordination) refuses WITHOUT re-prompting.
	cpMgr.approve.Store(true)
	beforeGuestApproved := cpMgr.cards.Load()
	guestApproveThenUnreviewed := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    try:
        con.execute("SELECT COUNT(*) FROM review_runs").fetchone()
    except sqlite3.Error:
        pass
    con.execute("SELECT COUNT(*) FROM workers").fetchone()
`
	rawApp, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestApproveThenUnreviewed}, runner.Run)
	testutil.FailErr(t, "invoke python guest approved then unreviewed", err)
	var pyAppOut portablepython.ToolResponse
	testutil.FailErr(t, "decode python guest approved then unreviewed", json.Unmarshal([]byte(rawApp), &pyAppOut))
	if pyAppOut.ExitCode == 0 || cpMgr.cards.Load() != beforeGuestApproved+1 || cpMgr.lastSub != "review" {
		t.Fatalf("approved then unreviewed follow-up in python guest: exit=%d cards=%d (want %d) subject=%q raw=%s", pyAppOut.ExitCode, cpMgr.cards.Load(), beforeGuestApproved+1, cpMgr.lastSub, rawApp)
	}
}
