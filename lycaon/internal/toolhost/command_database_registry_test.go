package toolhost

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposedAskSQLRegistry(t *testing.T) { composedRegistry(t, false) }
func composedRegistry(t *testing.T, python bool) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	t.Setenv(prompts.DatabaseTrialEnv, string(prompts.DatabaseWorked))
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	home := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "root", f.Dir)
	peer := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "peer", peer)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	// Prompts put the primary first. Deliberately let attachment order differ
	// so the binding must be matched by identity even in a fresh registry.
	if !python {
		_, err = f.Database.ExecContext(ctx, "UPDATE project_roots SET added_at='2001-01-01T00:00:00Z' WHERE project_id=? AND id='peer'", testdbseed.DefaultProjectID)
		testutil.FailErr(t, "place peer before primary", err)
	}
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)
	session := sessionstore.NewSQL(f.Database).Sessions
	sess, err := session.SetMode(ctx, f.Session, api.SessionModeAsk)
	testutil.FailErr(t, "Ask mode", err)
	registry := project.NewSQLRegistry(f.Database)
	service := sessionscope.New(session)
	service.SetProjects(registry)
	folders := scratch.New(home)
	folders.BindNames(session)
	testutil.FailErr(t, "install namespace", service.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", service.CloseDatabases()) })
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"), 0600))
	life := new(execution.Lifetime)
	life.SetScratch(folders)
	tcService := toolcontext.New(session, nil, service, limits.New(settings.SessionLimits{}, service), profiles.New(session, nil, service), nil, life)
	tcService.SetProjects(registry)
	var latest tools.ToolContext
	restricted := false
	f.Configure = func(tc *tools.ToolContext) {
		live, err := tcService.Build(ctx, sess, tc.ProfileID(), inject.Machine{ProfileID: tc.ProfileID()})
		testutil.FailErr(t, "tool context", err)
		tc.Source.Roots = live.Source.Roots
		tc.Source.ActiveRootID = live.Source.ActiveRootID
		tc.Source.ReadOnly = restricted
		tc.Source.AskMode = sess.Mode == api.SessionModeAsk
		tc.Host.Databases = live.Host.Databases
		latest = *tc
		if (tc.Host.Databases == nil) != (os.Getenv(prompts.DatabaseTrialEnv) == string(prompts.DatabaseAbsent)) {
			t.Fatal("database runtime did not honor the requested control")
		}
	}
	if python {
		sess, err = session.SetMode(ctx, f.Session, api.SessionModeAgent)
		testutil.FailErr(t, "enable seed writer", err)
		saved := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE guest_saved AS SELECT path,callee FROM calls'`)
		if saved.Status != 0 || saved.CompletedEffects == 0 {
			t.Fatalf("seed failed %+v", saved)
		}
		private, err := folders.DatabasePath("abcdefghij")
		testutil.FailErr(t, "database directory", err)
		unchanged := protectSavedDatabase(t, f, private)
		initial := latest.Host.Databases
		root, err := initial.Lookup("root.db")
		testutil.FailErr(t, "seed identity", err)
		for _, active := range []string{"peer", "root"} {
			_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET workspace_root_id=? WHERE id=?", active, f.Session)
			testutil.FailErr(t, "change active root", err)
			sess, err = session.Get(ctx, f.Session)
			testutil.FailErr(t, "refresh session", err)
			got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'SELECT path,callee FROM guest_saved'`)
			if latest.Source.ActiveRootID != active || got.Status != 0 || got.Stdout != "source.go|Callee\n" || got.CompletedEffects != 0 {
				t.Fatalf("active root %s became %s, %+v", active, latest.Source.ActiveRootID, got)
			}
			unchanged(t)
			testutil.FailErr(t, "explicit identity changed with cwd", initial.Guard(ctx, []string{root.Key}, func() error { return nil }))
		}
		sess, err = session.SetMode(ctx, f.Session, api.SessionModeAsk)
		testutil.FailErr(t, "restore read-only guest", err)
		if err := initial.Guard(ctx, []string{root.Key}, func() error { t.Fatal("writer survived mode change"); return nil }); err == nil {
			t.Fatal("accepted stale binding")
		}
		pythonRegistryProbe(t, f, service, tcService, sess)
		unchanged(t)
		testutil.FailErr(t, "cleanup", folders.Remove("abcdefghij"))
		return
	}
	exerciseFreshAsk(t, ctx, f, home)
	checkQueryCitations(t, f)
	ctx = sandbox.WithSessionID(ctx, f.Session)
	j := databaseJourney{f: f, peer: peer, service: service, registry: registry, latest: &latest}
	j.routes(t, ctx, func(route string, readOnly bool) *api.Session {
		if route == "agent" && sess.Mode != api.SessionModeAgent {
			sess, err = session.SetMode(ctx, f.Session, api.SessionModeAgent)
			testutil.FailErr(t, "enable agent", err)
		}
		restricted = readOnly
		return sess
	})
	j.restrictedPeer(t, ctx, sess)
	j.publication(t, ctx, sess, func(mode api.SessionMode) {
		sess, err = session.SetMode(ctx, f.Session, mode)
		testutil.FailErr(t, "mode change", err)
	})
	testutil.FailErr(t, "dispose", folders.Remove("abcdefghij"))
}

type databaseJourney struct {
	f           *programtest.Fixture
	peer        string
	service     *sessionscope.Service
	registry    *project.SQLRegistry
	latest      *tools.ToolContext
	lastRows    []map[string]any
	lastExample string
}

func exerciseFreshAsk(t *testing.T, ctx context.Context, f *programtest.Fixture, home string) {
	t.Helper()
	registryStockCLI(t, f)
	for _, probe := range []struct{ script, want string }{
		{`ls @db`, "peer.db\nrecords.db\nroot.db\n"},
		{`stat -c '%s' @db/peer.db "$db/root.db"`, "0\n0\n"},
		{`cd @db && stat -c '%s' root.db peer.db`, "0\n0\n"},
		{`cd @db && sqlite3 root.db 'select 6*7'`, "42\n"},
		{`sqlite3 "$db/root.db" 'select 40+2'`, "42\n"},
		// A dispatcher's child keeps the read mode sqlite3 selects in Ask.
		{`env sqlite3 "$db/root.db" 'select 40+2'`, "42\n"},
		{`sqlite3 "$db/root.db" "select path from files where lang='go'"`, "source.go\n"},
		{`sqlite3 "$db/root.db" "create temp table t(x);insert into t values(33);select x from t" | cat`, "33\n"},
		{`sqlite3 "$db/root.db" "attach database '$db/peer.db' as peer;select count(*) from peer.files"`, "0\n"},
	} {
		raw, err := f.Call(t, ctx, probe.script)
		if err != nil {
			t.Fatalf("%s: %v (%s)", probe.script, err, raw)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.Stdout != probe.want {
			t.Fatalf("%s: %+v", probe.script, outcome)
		}
	}
	exerciseDatabaseRecovery(t, ctx, f)
	// Scope identity separates saved investigations. Confirm token binding
	// in this empty view before staging the independent write journey.
	effective := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), ReadGlobs: []string{".", "{self}/**", "{job}/**", "source.go"}}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{effective} })
	defer f.Boundary.SetProfileSource(nil)
	out := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT path FROM files WHERE lang='go'"`)
	if out.Status != 0 || out.CompletedEffects != 0 || out.Stdout != "source.go\n" {
		t.Fatalf("templated read scope: %+v", out)
	}
	if state := f.Executions(t); state["command"] != "" || state["sqlite3"] == "" {
		t.Fatalf("owner receipts: %v", state)
	}
	if _, err := os.Stat(filepath.Join(home, enginepaths.SessionDatabaseDirName)); !os.IsNotExist(err) {
		t.Fatal("read-only command created a private area", err)
	}
}

func (j *databaseJourney) routes(t *testing.T, ctx context.Context, configure func(string, bool) *api.Session) {
	t.Helper()
	f := j.f
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	// A coordinator may maintain session state while project writes are
	// limited to its orchestration documents. Preserve that restriction.
	effective := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), WriteGlobs: []string{"blueprints/**"}}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{effective} })
	if err := f.Boundary.AssertWriteScope(ctx, f.Dir, "source.go", "fixture"); err == nil {
		t.Fatal("unrestricted project write in coordinator control")
	}
	for i, route := range []string{"ask", "agent", "readonly", "profile", "hidden", "absent", "undisclosed", "agent"} {
		arm := prompts.DatabaseWorked
		if route == "absent" || route == "undisclosed" {
			arm = prompts.DatabaseDiscovery(route)
		}
		t.Setenv(prompts.DatabaseTrialEnv, string(arm))
		current := configure(route, route == "readonly" || arm != prompts.DatabaseWorked)

		rows, claim, example := j.render(t, ctx, current, engine, route, arm, &effective)
		if example == "" {
			continue
		}
		j.lastRows, j.lastExample = rows, example
		j.executeRoute(t, ctx, current, rows, claim, example, route, i > 0)
		if route == "ask" || route == "agent" {
			t.Setenv(prompts.DatabaseTrialEnv, "")
			_, binding, discovery := j.render(t, ctx, current, engine, route, prompts.DatabaseIndex, &effective)
			out := callComposedProgram(t, f, discovery)
			if !binding.Index || binding.Operand != claim.Operand || out.Status != 0 || out.CompletedEffects != 0 ||
				!strings.Contains(out.Stdout, "definitions") || !strings.Contains(out.Stdout, "calls") {
				t.Fatalf("%s: index discovery failed %+v %+v", route, binding, out)
			}
		}
		if route == "ask" {
			for _, variant := range []prompts.DatabaseDiscovery{prompts.DatabaseWithExample, prompts.DatabaseWithScope, prompts.DatabaseDirect} {
				t.Setenv(prompts.DatabaseTrialEnv, string(variant))
				_, binding, commandLine := j.render(t, ctx, current, engine, route, variant, &effective)
				if !binding.Compact.Ranking || binding.Writable || binding.Operand != claim.Operand || commandLine != example {
					t.Fatalf("unreachable compact example %s: %+v", variant, binding)
				}
				out := callComposedProgram(t, f, commandLine)
				if out.Status != 0 || out.CompletedEffects != 0 || out.Stdout != "Callee|1\n" {
					t.Fatalf("read-only example %s: %+v", variant, out)
				}
			}
		}
	}
	j.checkReadRevocation(t, ctx, &effective)
}

func (j *databaseJourney) render(t *testing.T, ctx context.Context, sess *api.Session, engine *prompts.FileTemplateEngine, route string, arm prompts.DatabaseDiscovery, effective *sandbox.ToolProfile) ([]map[string]any, prompts.DatabaseClaim, string) {
	t.Helper()
	service, f := j.service, j.f
	offered := []string{"command", "python"}
	effects := toolcontract.AllCommandEffects()
	if route != "agent" {
		effects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	}
	effective.CommandEffects = toolcontract.AllCommandEffects()
	if route == "profile" {
		effective.CommandEffects = effects
	}
	if route == "hidden" {
		offered = []string{"recall"}
	}
	plan := toolsurface.Compile(offered, nil)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{offered[0]: true, "python": route != "hidden"}, CommandEffects: effects}}, RootCount: 2, SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	rows, _, _, omitted := service.PromptRootRows(ctx, sess)
	rows = service.ProjectDatabases(ctx, sess.ID, "fixture", rows)
	if len(rows) != 2 {
		t.Fatalf("missing roots: %#v", rows)
	}
	vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": rows, "workspace_roots_omitted_count": omitted})
	testutil.FailErr(t, "projection", err)
	projected := vars["workspace_roots"].([]map[string]any)
	claim, shown := projected[0]["database"].(prompts.DatabaseClaim)
	if shown != (route != "hidden" && arm != prompts.DatabaseAbsent && arm != prompts.DatabaseUndisclosed) || claim.Writable != (route == "agent") {
		t.Fatalf("%s: wrong claims %#v", route, projected)
	}
	rendered, err := engine.Render(ctx, "partials/workspace-roots.md", vars)
	testutil.FailErr(t, "render", err)
	cold, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}).Render(ctx, "partials/workspace-roots.md", vars)
	testutil.FailErr(t, "fresh render", err)
	if claim.PythonHelp || claim.PythonOperand.Basename != "" || strings.Contains(rendered, "sqlite3.connect(") {
		t.Fatal("workspace guest advertised without a verified runtime")
	}
	if rendered != cold {
		t.Fatalf("%s: stale renderer", route)
	}
	if !shown {
		if strings.Contains(rendered, "$db/") {
			t.Fatal("operand reached hidden route")
		}
		if arm != prompts.DatabaseWorked {
			raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "select path from files"`)
			var out command.ProgramOutcome
			if err == nil {
				testutil.FailErr(t, "control outcome", json.Unmarshal([]byte(raw), &out))
			}
			succeeded := err == nil && out.Status == 0
			if succeeded != (arm == prompts.DatabaseUndisclosed) || succeeded && out.Stdout != "source.go\n" {
				t.Fatalf("control %s wrong dispatch: %s (%v)", arm, raw, err)
			}
		}
		return nil, prompts.DatabaseClaim{}, ""
	}
	if route == "ask" && arm == prompts.DatabaseWorked {
		t.Run("reference-cli", func(t *testing.T) { verifyCallerCLI(t, f, reader, claim.Operand) })
	}
	var example string
	for i, segment := range strings.Split(rendered, "`") {
		if i%2 == 1 && strings.HasPrefix(segment, "sqlite3 ") {
			if example != "" {
				t.Fatal("ambiguous example")
			}
			example = segment
		}
	}
	if !(claim.Example || claim.Index) || !strings.HasPrefix(example, "sqlite3 "+claim.Operand+" ") {
		t.Fatalf("missing executable example for %s", route)
	}

	return rows, claim, example
}

func (j *databaseJourney) executeRoute(t *testing.T, ctx context.Context, sess *api.Session, rows []map[string]any, claim prompts.DatabaseClaim, example, route string, warm bool) {
	t.Helper()
	f, service, peer, latest := j.f, j.service, j.peer, j.latest
	retained, err := databaseCacheBudget()
	testutil.FailErr(t, "cache admission", err)
	frame := service.DatabaseFrame(ctx, sess, "fixture")
	candidate, ok := rows[0]["database_candidate"].(prompts.DatabaseCandidate)
	if !ok || candidate.RootGeneration != frame.Epoch() || candidate.Namespace != frame.Namespace() || candidate.Operand != claim.Operand || candidate.RootID != "root" {
		t.Fatal("cue does not identify current root", candidate)
	}
	listed, err := frame.Visible(ctx)
	testutil.FailErr(t, "visible names", err)
	primary, err := frame.Lookup("root.db")
	testutil.FailErr(t, "primary identity", err)
	other, err := frame.Lookup("peer.db")
	testutil.FailErr(t, "peer identity", err)
	if len(listed) != 3 || primary.RootID() != candidate.RootID || other.RootID() != "peer" || !slices.Contains(listed, primary) || !slices.Contains(listed, other) {
		t.Fatal("listing drift", listed)
	}
	rawList, err := f.Call(t, ctx, `ls "$db"`)
	testutil.FailErr(t, "list root entries", err)
	var names command.ProgramOutcome
	testutil.FailErr(t, "list names", json.Unmarshal([]byte(rawList), &names))
	if names.Status != 0 || !slices.Equal(strings.Fields(names.Stdout), []string{other.Name, workspace.RecordsName, primary.Name}) {
		t.Fatalf("listing %s", rawList)
	}
	checkIdentity := func() {
		t.Helper()
		actual := latest.Host.Databases
		current, err := actual.Lookup(primary.Name)
		if err != nil || current != primary || actual.Epoch() != candidate.RootGeneration || actual.Namespace() != candidate.Namespace {
			t.Fatalf("binding drift on %s: %#v %v", route, current, err)
		}
	}
	checkIdentity()
	cache, err := frame.SyntaxCache(retained)
	testutil.FailErr(t, "cache", err)
	before := cache.Stats()
	raw, err := f.Call(t, ctx, example)
	if err != nil {
		t.Fatalf("example %s: %v (%s)", route, err, raw)
	}
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode example", json.Unmarshal([]byte(raw), &outcome))
	if outcome.Stdout != "Callee|1\n" || outcome.Status != 0 {
		t.Fatalf("ranking %s: %+v", route, outcome)
	}
	checkIdentity()
	after := cache.Stats()
	if warm && (after.Hits <= before.Hits || after.Misses != before.Misses) {
		t.Fatalf("unchanged authorized source reparsed across %s: before %+v after %+v", route, before, after)
	}
	raw, err = f.Call(t, ctx, "sqlite3 "+claim.Operand+" 'create table if not exists saved(i);insert into saved values(1)'")
	if claim.Writable {
		if err != nil {
			t.Fatalf("writable %s: %v (%s)", route, err, raw)
		}
		var write command.ProgramOutcome
		testutil.FailErr(t, "decode write", json.Unmarshal([]byte(raw), &write))
		if write.Status != 0 || write.CompletedEffects == 0 {
			t.Fatalf("missing durable effect %+v", write)
		}
		raw, err = f.Call(t, ctx, "printf overwritten > source.go")
		if err == nil {
			var blocked command.ProgramOutcome
			testutil.FailErr(t, "decode project denial", json.Unmarshal([]byte(raw), &blocked))
			if blocked.Status == 0 || blocked.CompletedEffects != 0 {
				t.Fatalf("session authority permitted product change: %+v", blocked)
			}
		}
		content, err := os.ReadFile(filepath.Join(f.Dir, "source.go"))
		testutil.FailErr(t, "product file", err)
		if string(content) != "package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n" {
			t.Fatal("product write escaped its grant")
		}
	} else {
		testutil.FailErr(t, "typed refusal", err)
		var denied command.ProgramOutcome
		testutil.FailErr(t, "decode denial", json.Unmarshal([]byte(raw), &denied))
		if denied.Status == 0 || denied.CompletedEffects != 0 || denied.UncertainEffects != 0 || denied.Refusal == nil || denied.Refusal.Code != "COMMAND_DATABASE_STOPPED" || denied.Refusal.Details["database_kind"] != string(shell.ReadOnly) {
			t.Fatalf("read-only %s: %s", route, raw)
		}
	}
	checkIdentity()
	t.Logf("hook trace route=%s epoch=%d root=%s name=%s read_program=%s writable=%v", route, frame.Epoch(), candidate.RootID, primary.Name, outcome.ProgramID, claim.Writable)
	if route == "readonly" {
		testutil.FailErr(t, "nested cwd", os.Mkdir(filepath.Join(f.Dir, "nested"), 0700))
		testutil.FailErr(t, "peer fact", os.WriteFile(filepath.Join(peer, "source.go"), []byte("package peer\nfunc Other() {}\n"), 0600))
		raw, err = f.Call(t, ctx, `cd nested && sqlite3 "$db/root.db" "ATTACH DATABASE '$db/peer.db' AS peer; SELECT a.path,a.name,b.name FROM main.definitions a JOIN peer.definitions b USING(path) WHERE a.kind='function' AND b.kind='function' ORDER BY a.name"`)
		testutil.FailErr(t, "join in nested cwd", err)
		var joined command.ProgramOutcome
		testutil.FailErr(t, "decode join", json.Unmarshal([]byte(raw), &joined))
		if joined.Status != 0 || joined.Stdout != "source.go|Callee|Other\nsource.go|Caller|Other\n" {
			t.Fatalf("cross-root facts: %+v", joined)
		}
		t.Logf("hook trace nested cwd primary=%s peer=%s rows=%q", primary.RootID(), other.RootID(), joined.Stdout)
		raw, err = f.Call(t, ctx, "sqlite3 "+claim.Operand+" 'select sum(i) from saved'")
		testutil.FailErr(t, "query saved data", err)
		var read command.ProgramOutcome
		testutil.FailErr(t, "decode saved", json.Unmarshal([]byte(raw), &read))
		if read.Status != 0 || read.Stdout != "1\n" {
			t.Fatal("unexpected durable result", read)
		}
	}
}

func (j *databaseJourney) restrictedPeer(t *testing.T, ctx context.Context, sess *api.Session) {
	t.Helper()
	f, service, peer := j.f, j.service, j.peer
	// A committed request is not a write grant. The restricted profile can
	// keep notes and ask for a plan, but cannot prepare a product change.
	raw, err := f.Call(t, ctx, `sqlite3 "$db/peer.db" "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Changed' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Other'"`)
	testutil.FailErr(t, "submit restricted destination", err)
	var proposed command.ProgramOutcome
	testutil.FailErr(t, "restricted request", json.Unmarshal([]byte(raw), &proposed))
	if proposed.Status != 0 || proposed.CompletedEffects != 1 {
		t.Fatalf("request receipt %s", raw)
	}
	raw, err = f.Call(t, ctx, `sqlite3 "$db/peer.db" "SELECT state,reason,changed_files,(SELECT count(*) FROM howl.edit_hunks) FROM howl.edit_plans"`)
	testutil.FailErr(t, "check scope", err)
	var refusal command.ProgramOutcome
	testutil.FailErr(t, "refusal evidence", json.Unmarshal([]byte(raw), &refusal))
	if refusal.Status != 0 || refusal.Stdout != "refused|destination_scope|0|0\n" {
		t.Fatalf("unscoped plan %s", raw)
	}
	unchanged, err := os.ReadFile(filepath.Join(peer, "source.go"))
	testutil.FailErr(t, "check peer", err)
	if string(unchanged) != "package peer\nfunc Other() {}\n" {
		t.Fatal("restricted plan touched source")
	}

	// A disappearing peer must fail closed for that reader only. Recreating
	// a directory with the same path cannot revive an outstanding lease.
	beforeMove := service.DatabaseFrame(ctx, sess, "fixture")
	peerEntry, err := beforeMove.Lookup("peer.db")
	testutil.FailErr(t, "peer binding", err)
	rootEntry, err := beforeMove.Lookup("root.db")
	testutil.FailErr(t, "main binding", err)
	testutil.FailErr(t, "move peer", os.Rename(peer, peer+".away"))
	during := service.DatabaseFrame(ctx, sess, "fixture")
	if _, err := during.Lookup("peer.db"); err == nil {
		t.Fatal("missing directory still offered")
	}
	testutil.FailErr(t, "replace peer", os.Mkdir(peer, 0700))
	if err := beforeMove.Guard(ctx, []string{peerEntry.Key}, func() error { t.Fatal("stale peer"); return nil }); err == nil {
		t.Fatal("different directory authorized")
	}
	testutil.FailErr(t, "independent main", beforeMove.Guard(ctx, []string{rootEntry.Key}, func() error { return nil }))
	testutil.FailErr(t, "remove replacement", os.Remove(peer))
	testutil.FailErr(t, "restore peer", os.Rename(peer+".away", peer))
	if err := beforeMove.Guard(ctx, []string{peerEntry.Key}, func() error { t.Fatal("revived peer"); return nil }); err == nil {
		t.Fatal("old frame regained a lost checkout")
	}
	f.Boundary.SetProfileSource(nil)
}

type databaseReviewJourney struct {
	*databaseJourney
	sess      *api.Session
	tc        tools.ToolContext
	entry     workspace.Entry
	revisions native.ExecutionRevisions
	ledger    *sourceledger.Store
	mutations *projectsource.SourceMutationService
	run       func(string) command.ProgramOutcome
	verify    func(string)
	source    string
}

func (j *databaseJourney) publication(t *testing.T, ctx context.Context, sess *api.Session, switchMode func(api.SessionMode)) {
	t.Helper()
	f := j.f
	registrySQLStreams(t, f)
	run := func(sql string) command.ProgramOutcome {
		raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "`+sql+`"`)
		if err != nil {
			t.Fatalf("request %s: %s (%v)", sql, raw, err)
		}
		var result command.ProgramOutcome
		testutil.FailErr(t, "decode review command", json.Unmarshal([]byte(raw), &result))
		if result.Status != 0 {
			t.Fatalf("failed request %s: %+v", sql, result)
		}
		return result
	}
	if run("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Next' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Callee'").CompletedEffects == 0 {
		t.Fatal("request lacked a receipt")
	}
	if got := run("SELECT state,(SELECT count(*) FROM howl.edit_hunks) FROM howl.edit_plans").Stdout; got != "ready|2\n" {
		t.Fatal("unexpected intent", got)
	}
	source := filepath.Join(f.Dir, "source.go")
	verify := func(name string) {
		data, err := os.ReadFile(source)
		testutil.FailErr(t, "read source", err)
		if string(data) != "package src\nfunc Caller(){ "+name+"() }\nfunc "+name+"(){}\n" {
			t.Fatalf("unexpected source %q", data)
		}
	}
	verify("Callee")
	tc := *j.latest
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(f.Database, ledger)
	defer mutations.Close()
	tc.Source.SourceLedger, tc.Source.SourceMutations = ledger, mutations
	tc.Identity.UserTurn = 1
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	revisions := native.ExecutionRevisions{Boundary: f.Boundary, Memory: memory}
	var entry workspace.Entry
	for _, e := range tc.Host.Databases.Entries() {
		if e.RootID() == "root" {
			entry = e
		}
	}

	review := databaseReviewJourney{j, sess, tc, entry, revisions, ledger, mutations, run, verify, source}
	in := review.stdinConsent(t, ctx)
	review.applyAndUndo(t, ctx, in)
	exerciseDatabaseJournal(t, review.tc, revisions, entry, f.Dir, func(revoke bool) {
		mode := api.SessionModeAgent
		if revoke {
			mode = api.SessionModeAsk
		}
		switchMode(mode)
	})
	review.rename(t, ctx)
}

func (j *databaseReviewJourney) stdinConsent(t *testing.T, ctx context.Context) shell.Invocation {
	t.Helper()
	f, run, memory, entry, tc := j.f, j.run, j.revisions.Memory, j.entry, j.tc
	frame := tc.Host.Databases

	stdinDrop := func(value string, approved bool) {
		t.Helper()
		raw, err := f.Call(t, ctx, `printf 'create temp table inputs as select `+value+` as value;DROP TABLE saved;' | sqlite3 "$db/root.db"`)
		if err != nil {
			if approved {
				t.Fatal("approved drop refused", err)
			}
			return
		}
		var result command.ProgramOutcome
		testutil.FailErr(t, "decode drop", json.Unmarshal([]byte(raw), &result))
		if (result.Status == 0) != approved || (result.CompletedEffects != 0) != approved {
			t.Fatal("drop disposition", approved, result)
		}
	}
	stdinDrop("1", false)
	if got := run("select count(*) from saved").Stdout; got == "0\n" {
		t.Fatal("queue already gone")
	}
	in, err := frame.ReviewOperand(entry, projectpaths.DatabaseBudget{Memory: memory}, false)
	testutil.FailErr(t, "review authority", err)
	meta, err := shell.Inspect(ctx, in)
	testutil.FailErr(t, "review generation", err)
	pending, err := frame.PendingWrites(ctx, entry, meta.Generation, projectpaths.DatabaseBudget{Memory: memory})
	testutil.FailErr(t, "review pending", err)
	if len(pending) != 1 || len(pending[0].Impacts) != 1 || pending[0].Impacts[0].Table != "saved" || pending[0].Impacts[0].Effect != "drop table" || pending[0].Impacts[0].Rows != 2 {
		t.Fatalf("drop challenge %+v", pending)
	}
	c := pending[0]
	if _, err := frame.DecideWrite(ctx, entry, meta.Generation, c.ID, c.Digest+"x", true, projectpaths.DatabaseBudget{Memory: memory}); err == nil {
		t.Fatal("wrong digest authorized")
	}
	_, err = frame.DecideWrite(ctx, entry, meta.Generation, c.ID, c.Digest, true, projectpaths.DatabaseBudget{Memory: memory})
	testutil.FailErr(t, "person consent", err)
	stdinDrop("2", false)
	stdinDrop("1", true)
	if got := run("select count(*) from sqlite_schema where name='saved'").Stdout; got != "0\n" {
		t.Fatal("drop did not persist", got)
	}
	if _, err := frame.DecideWrite(ctx, entry, meta.Generation, c.ID, c.Digest, true, projectpaths.DatabaseBudget{Memory: memory}); err == nil {
		t.Fatal("approval replay")
	}
	return in
}

func (j *databaseReviewJourney) applyAndUndo(t *testing.T, ctx context.Context, in shell.Invocation) {
	t.Helper()
	tc, entry, memory, revisions := j.tc, j.entry, j.revisions.Memory, j.revisions
	source, verify, run := j.source, j.verify, j.run
	f, ledger, sess, registry, mutations := j.f, j.ledger, j.sess, j.registry, j.mutations
	reviews, err := tc.Host.Databases.Reviews(entry.Key, projectpaths.DatabaseBudget{Memory: memory}, nil)
	testutil.FailErr(t, "lookup", err)
	stored, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	reviews.Close()
	if len(stored) != 1 {
		t.Fatal("missing preview")
	}
	item := stored[0]
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	owner, err := PersonDatabaseReviews(ctx, tc, entry, revisions, item.Intent.SnapshotID)
	testutil.FailErr(t, "reopen", err)
	defer owner.Close()
	preview, err := owner.Inspect(ctx, item.Intent.PlanID, item.Digest)
	testutil.FailErr(t, "inspect", err)
	changes, done, err := revisions.DatabaseChanges(ctx, tc, entry, preview.Preview, preview.Bases)
	testutil.FailErr(t, "diff", err)
	done()
	if len(changes) != 1 || changes[0].Path != source {
		t.Fatalf("unexpected changes %+v", changes)
	}
	verify("Callee")
	tc.Files.FileChangeReview = func(_ context.Context, current []tools.FileChange) error {
		if len(current) != 1 || current[0].Preview.AfterSHA256 != changes[0].Preview.AfterSHA256 {
			return workspace.ErrStale
		}
		return nil
	}
	var journalID string
	for range 2 {
		applied, err := owner.Decide(ctx, item.Intent.PlanID, item.Digest, true, revisions.PublishDatabaseChanges(tc, entry, func(string, []string) (func(), bool) { return func() {}, true }))
		if err != nil || applied.State != "applied" || len(applied.JournalIDs) != 1 {
			t.Fatalf("bad disposition %+v: %v", applied, err)
		}
		if journalID != "" && journalID != applied.JournalIDs[0] {
			t.Fatal("approval replay duplicated the source journal")
		}
		journalID = applied.JournalIDs[0]
		yes, settled := native.ObserveReviewedPublication(tc, entry)(ctx, applied.JournalIDs[0])
		if !yes || !settled {
			t.Fatal("source journal status lost")
		}
		verify("Next")
	}
	if got := run("SELECT name FROM definitions WHERE name IN ('Updated','Next','Callee')").Stdout; got != "Next\n" {
		t.Fatal("graph retained pre-publication binding", got)
	}
	var fileID, oldVersion, newVersion string
	err = f.Database.QueryRowContext(ctx, `SELECT e.file_id,e.before_version_id,e.after_version_id FROM source_effects e JOIN source_operations o ON e.operation_id=o.id WHERE o.project_id=? AND o.session_id=? AND e.root_id=? AND o.operation_key=?`, sess.ProjectID, sess.ID, entry.RootID(), journalID).Scan(&fileID, &oldVersion, &newVersion)
	testutil.FailErr(t, "locate source history", err)
	inverse, err := ledger.History.ReadRestorableVersion(ctx, sess.ProjectID, oldVersion)
	testutil.FailErr(t, "read source history", err)
	if inverse.FileID != fileID || string(inverse.Content) != changes[0].Preview.Before || textfile.SHA256(inverse.Content) != changes[0].Preview.BeforeSHA256 {
		t.Fatal("inverse preview differs from original source review")
	}
	current, err := registry.Get(ctx, sess.ProjectID)
	testutil.FailErr(t, "review project", err)
	request := projectsource.SourceVersionRestoreRequest{Version: inverse, FileID: fileID, RootID: entry.RootID(), Path: "source.go", Base: api.SourceTip{State: api.SourceTipStateContent, Sha256: changes[0].Preview.AfterSHA256}, SessionID: sess.ID, Turn: 2}
	restored, err := mutations.Versions.Restore(ctx, uuid.NewString(), current, request)
	testutil.FailErr(t, "reviewed inverse", err)
	if !restored.Changed || restored.PreviousVersionID != newVersion || restored.SHA256 != inverse.SHA256 {
		t.Fatalf("unexpected inverse lineage %+v", restored)
	}
	verify("Callee")
	if got := run("SELECT name FROM definitions WHERE name IN ('Updated','Next','Callee')").Stdout; got != "Callee\n" {
		t.Fatal("graph retained reverted declaration", got)
	}

	j.tc = tc
	j.graphAuthorization(t, ctx, in, current, request)
}

func (j *databaseReviewJourney) graphAuthorization(t *testing.T, ctx context.Context, in shell.Invocation, current *project.Project, request projectsource.SourceVersionRestoreRequest) {
	t.Helper()
	run, source, f, mutations := j.run, j.source, j.f, j.mutations
	memory, entry, frame := j.revisions.Memory, j.entry, j.tc.Host.Databases
	budget := projectpaths.DatabaseBudget{Memory: memory}
	run("CREATE TABLE names(value TEXT);INSERT INTO names VALUES ('original')")
	const change = "UPDATE names SET value=(SELECT name FROM definitions WHERE name IN ('Updated','Next','Callee') ORDER BY name LIMIT 1)"
	blocked := func(change, before string) {
		t.Helper()
		raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "`+change+`"`)
		testutil.FailErr(t, "dispatch unapproved change", err)
		var denied command.ProgramOutcome
		testutil.FailErr(t, "decode graph refusal", json.Unmarshal([]byte(raw), &denied))
		if denied.Status == 0 || denied.CompletedEffects != 0 || denied.UncertainEffects != 0 || denied.StopCode != "COMMAND_DATABASE_STOPPED" {
			t.Fatal("unexpected graph disposition", denied)
		}
		if got := run("SELECT value FROM names").Stdout; got != before {
			t.Fatal("changed without matching authorization", got)
		}
	}
	authorize := func() {
		t.Helper()
		m, err := shell.Inspect(ctx, in)
		testutil.FailErr(t, "graph generation", err)
		queue, err := frame.PendingWrites(ctx, entry, m.Generation, budget)
		testutil.FailErr(t, "graph receipt", err)
		if len(queue) != 1 || len(queue[0].Impacts) != 1 || queue[0].Impacts[0].Table != "names" || !strings.HasPrefix(queue[0].Impacts[0].Effect, "update") {
			t.Fatalf("graph challenges %+v", queue)
		}
		_, err = frame.DecideWrite(ctx, entry, m.Generation, queue[0].ID, queue[0].Digest, true, budget)
		testutil.FailErr(t, "approve graph update", err)
	}
	blocked(change, "original\n")
	authorize()
	testutil.FailErr(t, "replace source", os.WriteFile(source, []byte("package src\nfunc Caller(){ Updated() }\nfunc Updated(){}\n"), 0600))
	if _, err := mutations.Versions.Restore(ctx, uuid.NewString(), current, request); err == nil {
		t.Fatal("stale inverse overwrote an intervening edit")
	}
	blocked(change, "original\n")
	authorize()
	if got := run("SELECT name FROM definitions WHERE name IN ('Updated','Next','Callee')").Stdout; got != "Updated\n" {
		t.Fatalf("edited graph inventory %q; available %q", got, run("SELECT path,name FROM definitions").Stdout)
	}
	if got := run(change); got.CompletedEffects == 0 {
		t.Fatal("reviewed graph update lacked receipt", got)
	}
	if got := run("SELECT value FROM names").Stdout; got != "Updated\n" {
		t.Fatalf("authorized content absent %q; stored %q", got, run("SELECT quote(value) FROM names").Stdout)
	}
	rows := run("SELECT quote(name),kind,path FROM definitions ORDER BY name").Stdout
	const scalar = "(SELECT name FROM definitions WHERE name!='Caller' ORDER BY name LIMIT 1)"
	probe := run("SELECT quote(" + scalar + ")").Stdout
	saved := run("CREATE TABLE selection AS SELECT " + scalar + " AS result;SELECT quote(result) FROM selection").Stdout
	t.Logf("graph evidence rows=%q scalar=%q serialized=%q", rows, probe, saved)
	eligible := ""
	for _, line := range strings.Split(strings.TrimSpace(rows), "\n") {
		name, _, ok := strings.Cut(line, "|")
		if !ok || name == "''" || name == "NULL" {
			t.Fatalf("anonymous declaration in fixture %q", rows)
		}
		if eligible == "" && name != "'Caller'" {
			eligible = name + "\n"
		}
	}
	if eligible == "" || probe != saved || probe != eligible {
		t.Fatalf("unexplained scalar: rows=%q scalar=%q saved=%q", rows, probe, saved)
	}
	// Reuse the same broad scalar in a destructive operation. A literal
	// reset gives the retry a distinct before-image, even if the precise
	// selector above happened to produce the same name.
	reset := "UPDATE names SET value='original'"
	for _, step := range []struct{ sql, before, after string }{
		{reset, "Updated\n", "original\n"},
		{"UPDATE names SET value=" + scalar, "original\n", strings.Trim(strings.TrimSpace(eligible), "'") + "\n"},
	} {
		blocked(step.sql, step.before)
		authorize()
		if got := run(step.sql); got.CompletedEffects == 0 {
			t.Fatal("approved retry did not publish", got)
		}
		if got := run("SELECT value FROM names").Stdout; got != step.after {
			t.Fatalf("reviewed broad update got %q want %q", got, step.after)
		}
	}
}

func (j *databaseReviewJourney) rename(t *testing.T, ctx context.Context) {
	t.Helper()
	f, registry, sess, service := j.f, j.registry, j.sess, j.service
	entry, frame, lastExample, lastRows := j.entry, j.tc.Host.Databases, j.lastExample, j.lastRows
	label := "moved"
	_, err := registry.PatchRoot(ctx, sess.ProjectID, entry.RootID(), project.PatchRootParams{Label: &label})
	testutil.FailErr(t, "rename attachment", err)
	if err := frame.Guard(ctx, []string{entry.Key}, func() error { t.Fatal("revoked publication"); return nil }); err == nil {
		t.Fatal("stale publication allowed")
	}
	renewed := service.DatabaseFrame(ctx, sess, "fixture")
	if renewed == nil || renewed.Epoch() <= frame.Epoch() {
		t.Fatal("missing new epoch")
	}
	moved, err := renewed.Lookup("moved.db")
	if err != nil || moved.Key != entry.Key {
		t.Fatal("lost identity on rename", err)
	}
	if _, err := renewed.Lookup(entry.Name); err == nil {
		t.Fatal("stale alias accepted")
	}
	if raw, err := f.Call(t, ctx, lastExample); err == nil {
		var stale command.ProgramOutcome
		testutil.FailErr(t, "obsolete example", json.Unmarshal([]byte(raw), &stale))
		if stale.Status == 0 || stale.CompletedEffects != 0 {
			t.Fatal("obsolete example succeeded", stale)
		}
	}
	kick := map[string]any{"after": lastRows}
	service.RefreshDatabaseRows(ctx, sess.ID, "fixture", kick)
	if _, present := kick["after"].([]map[string]any)[0]["database_candidate"]; present {
		t.Fatal("stale kick kept an obsolete database")
	}
	if _, present := lastRows[0]["database_candidate"]; !present {
		t.Fatal("delivery mutated frozen rows")
	}
	exerciseDatabaseProjection(t, ctx, f, service, registry, sess)
	t.Logf("hook trace revoked_epoch=%d current_epoch=%d root=%s name=%s", frame.Epoch(), renewed.Epoch(), moved.RootID(), moved.Name)
}
