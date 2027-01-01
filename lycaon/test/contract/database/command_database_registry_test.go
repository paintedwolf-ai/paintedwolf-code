package database

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposedAskSQLRegistry(t *testing.T) { composedRegistry(t, false) }
func composedRegistry(t *testing.T, python bool) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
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
		if tc.Host.Databases == nil {
			t.Fatal("database runtime missing")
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
		pythonRegistryProbe(t, f, service, sess)
		unchanged(t)
		testutil.FailErr(t, "cleanup", folders.Remove(t.Context(), "abcdefghij"))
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
	registrySQLStreams(t, f)
	j.rename(t, ctx, sess)
	testutil.FailErr(t, "dispose", folders.Remove(t.Context(), "abcdefghij"))
}

type databaseJourney struct {
	f           *databaseFixture
	peer        string
	service     *sessionscope.Service
	registry    *project.SQLRegistry
	latest      *tools.ToolContext
	lastRows    []map[string]any
	lastExample string
}

func exerciseFreshAsk(t *testing.T, ctx context.Context, f *databaseFixture, home string) {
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
	// Recovery follows the shipped text through the active catalog and
	// through one named by the caller.
	t.Run("recovery/active", func(t *testing.T) { runDatabaseRecovery(t, ctx, f, nil) })
	t.Run("recovery/named", func(t *testing.T) { runDatabaseRecovery(t, ctx, f, extpackstest.StockCatalog(t)) })
	// Scope identity separates saved investigations. Confirm token binding
	// in this empty view before staging the independent write journey.
	effective := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), ReadGlobs: []string{".", "{self}/**", "{job}/**", "source.go"}}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{effective} })
	defer f.ResetProfile()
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
	for i, route := range []string{"ask", "agent", "readonly", "profile", "hidden", "agent"} {
		current := configure(route, route == "readonly")
		rows, claim, discovery := j.render(t, ctx, current, engine, route, &effective)
		if discovery == "" {
			continue
		}
		j.lastRows, j.lastExample = rows, discovery
		j.executeRoute(t, ctx, current, rows, claim, discovery, route, i > 0)
	}
}

func (j *databaseJourney) render(t *testing.T, ctx context.Context, sess *api.Session, engine *prompts.FileTemplateEngine, route string, effective *sandbox.ToolProfile) ([]map[string]any, prompts.DatabaseClaim, string) {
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
		offered = []string{"skills_read"}
	}
	plan := toolsurface.Compile(offered, nil)
	frame, err := service.DatabaseFrame(ctx, sess, "fixture")
	testutil.FailErr(t, "database frame", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{offered[0]: true, "python": route != "hidden"}, CommandEffects: effects}}, RootCount: 2, FolderDatabase: frame.ListsFolder(), SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	rows, _, _, omitted, err := service.PromptRootRows(ctx, sess)
	testutil.FailErr(t, "PromptRootRows", err)
	rows = service.ProjectDatabases(ctx, sess.ID, "fixture", rows)
	if len(rows) != 2 {
		t.Fatalf("missing roots: %#v", rows)
	}
	vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": rows, "workspace_roots_omitted_count": omitted})
	testutil.FailErr(t, "projection", err)
	projected := vars["workspace_roots"].([]map[string]any)
	claim, shown := projected[0]["database"].(prompts.DatabaseClaim)
	if shown != (route != "hidden") || claim.Index != shown || claim.Writable != (route == "agent") {
		t.Fatalf("%s: wrong claims %#v", route, projected)
	}
	if route != "hidden" && reader.CanQueryTable("definitions") != shown {
		t.Fatalf("%s: a folder's database is listed %t and its tables readable %t", route, shown, !shown)
	}
	rendered, err := engine.Render(ctx, "partials/workspace-roots.md", vars)
	testutil.FailErr(t, "render", err)
	cold, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}).Render(ctx, "partials/workspace-roots.md", vars)
	testutil.FailErr(t, "fresh render", err)
	if strings.Contains(rendered, "sqlite3.connect(") {
		t.Fatal("standing prompt carries a Python lesson")
	}
	if rendered != cold {
		t.Fatalf("%s: stale renderer", route)
	}
	if !shown {
		if strings.Contains(rendered, "$db/") {
			t.Fatal("operand reached hidden route")
		}
		return nil, prompts.DatabaseClaim{}, ""
	}
	if route == "ask" {
		t.Run("reference-cli", func(t *testing.T) { verifyCallerCLI(t, f, engine, claim.Operand) })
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
	if !strings.HasPrefix(example, "sqlite3 "+claim.Operand+" ") {
		t.Fatalf("missing executable example for %s", route)
	}

	return rows, claim, example
}

func (j *databaseJourney) executeRoute(t *testing.T, ctx context.Context, sess *api.Session, rows []map[string]any, claim prompts.DatabaseClaim, example, route string, warm bool) {
	t.Helper()
	f, service, peer, latest := j.f, j.service, j.peer, j.latest
	frame, err := service.DatabaseFrame(ctx, sess, "fixture")
	testutil.FailErr(t, "database frame", err)
	candidate, ok := rows[0]["database_candidate"].(prompts.DatabaseCandidate)
	if !ok || candidate.RootGeneration != frame.Epoch() || candidate.Operand != claim.Operand || candidate.RootID != "root" {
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
	if names.Status != 0 || !slices.Equal(strings.Fields(names.Stdout), []string{other.Name, recordrelations.RecordsName, primary.Name}) {
		t.Fatalf("listing %s", rawList)
	}
	checkIdentity := func() {
		t.Helper()
		actual := latest.Host.Databases
		current, err := actual.Lookup(primary.Name)
		if err != nil || current != primary || actual.Epoch() != candidate.RootGeneration || actual.Namespace() != frame.Namespace() {
			t.Fatalf("binding drift on %s: %#v %v", route, current, err)
		}
	}
	checkIdentity()
	cache := sourcecatalog.Process().Syntax
	before := cache.Stats()
	listing := callComposedProgram(t, f, example)
	tables := strings.Fields(listing.Stdout)
	if listing.Status != 0 || listing.CompletedEffects != 0 || !slices.Contains(tables, "definitions") || !slices.Contains(tables, "calls") {
		t.Fatalf("%s: discovery failed %+v", route, listing)
	}
	t.Logf("discovery route=%s tables=%q", route, listing.Stdout)
	raw, err := f.Call(t, ctx, "sqlite3 "+claim.Operand+" 'SELECT callee, count(DISTINCT path) FROM calls GROUP BY callee_id, callee'")
	if err != nil {
		t.Fatalf("graph read %s: %v (%s)", route, err, raw)
	}
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode graph read", json.Unmarshal([]byte(raw), &outcome))
	if outcome.Stdout != "Callee|1\n" || outcome.Status != 0 {
		t.Fatalf("graph read %s: %+v", route, outcome)
	}
	checkIdentity()
	// The tree tables are what the syntax cache serves.
	nodes := callComposedProgram(t, f, "sqlite3 "+claim.Operand+` "SELECT count(*)>0 FROM nodes WHERE path='source.go'"`)
	if nodes.Stdout != "1\n" || nodes.Status != 0 {
		t.Fatalf("tree read %s: %+v", route, nodes)
	}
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
		if denied.Status == 0 || denied.CompletedEffects != 0 || denied.UncertainEffects != 0 || denied.Refusal == nil || denied.Refusal.Code != policycode.CommandDatabaseStopped.String() || denied.Refusal.Details["database_reason"] != string(shell.ReadOnly) {
			t.Fatalf("read-only %s: %s", route, raw)
		}
	}
	checkIdentity()
	t.Logf("hook trace route=%s epoch=%d root=%s name=%s read_program=%s writable=%v", route, frame.Epoch(), candidate.RootID, primary.Name, outcome.ProgramID, claim.Writable)
	if route == "readonly" {
		testutil.FailErr(t, "nested cwd", os.Mkdir(filepath.Join(f.Dir, "nested"), 0700))
		testutil.FailErr(t, "peer fact", os.WriteFile(filepath.Join(peer, "source.go"), []byte("package peer\nfunc Other() {}\n"), 0600))
		testutil.FailErr(t, "peer namesake", os.WriteFile(filepath.Join(peer, "namesake.go"), []byte("package peer\nfunc Callee() {}\n"), 0600))
		raw, err = f.Call(t, ctx, `cd nested && sqlite3 "$db/root.db" "ATTACH DATABASE '$db/peer.db' AS peer; SELECT a.path,a.name,b.name FROM main.definitions a JOIN peer.definitions b USING(path) WHERE a.kind='function' AND b.kind='function' ORDER BY a.name"`)
		testutil.FailErr(t, "join in nested cwd", err)
		var joined command.ProgramOutcome
		testutil.FailErr(t, "decode join", json.Unmarshal([]byte(raw), &joined))
		if joined.Status != 0 || joined.Stdout != "source.go|Callee|Other\nsource.go|Caller|Other\n" {
			t.Fatalf("cross-root facts: %+v", joined)
		}
		t.Logf("hook trace nested cwd primary=%s peer=%s rows=%q", primary.RootID(), other.RootID(), joined.Stdout)
		// The peer's other file spells a definition like the callee. The call still
		// leads only to the definition it resolved to.
		leads := callComposedProgram(t, f, `sqlite3 "$db/root.db" "ATTACH DATABASE '$db/peer.db' AS peer; SELECT (SELECT count(*) FROM calls c JOIN peer.definitions d ON d.name=c.callee), (SELECT count(*) FROM calls c JOIN main.definitions d ON d.id=c.callee_id), (SELECT count(*) FROM calls c JOIN peer.definitions d ON d.id=c.callee_id)"`)
		if leads.Status != 0 || leads.Stdout != "1|1|0\n" {
			t.Fatalf("calls across equal spellings: %+v", leads)
		}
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
	// A disappearing peer must fail closed for that reader only. Recreating
	// a directory with the same path cannot revive an outstanding lease.
	beforeMove, err := service.DatabaseFrame(ctx, sess, "fixture")
	testutil.FailErr(t, "database frame", err)
	peerEntry, err := beforeMove.Lookup("peer.db")
	testutil.FailErr(t, "peer binding", err)
	rootEntry, err := beforeMove.Lookup("root.db")
	testutil.FailErr(t, "main binding", err)
	testutil.FailErr(t, "move peer", os.Rename(peer, peer+".away"))
	during, err := service.DatabaseFrame(ctx, sess, "fixture")
	testutil.FailErr(t, "database frame", err)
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
	f.ResetProfile()
}

func (j *databaseJourney) rename(t *testing.T, ctx context.Context, sess *api.Session) {
	t.Helper()
	f, registry, service := j.f, j.registry, j.service
	frame, lastExample, lastRows := j.latest.Host.Databases, j.lastExample, j.lastRows
	entry, err := frame.Lookup("root.db")
	testutil.FailErr(t, "root binding", err)
	label := "moved"
	_, err = registry.PatchRoot(ctx, sess.ProjectID, entry.RootID(), project.PatchRootParams{Label: &label})
	testutil.FailErr(t, "rename attachment", err)
	if err := frame.Guard(ctx, []string{entry.Key}, func() error { t.Fatal("revoked publication"); return nil }); err == nil {
		t.Fatal("stale publication allowed")
	}
	renewed, err := service.DatabaseFrame(ctx, sess, "fixture")
	testutil.FailErr(t, "database frame", err)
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
