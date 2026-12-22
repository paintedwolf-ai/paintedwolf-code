package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// The records entry is in every frame, whatever roots it holds. It resolves
// by mount identity, keeps only TEMP objects and never touches session storage.
func TestRecordsEntryInEveryFrame(t *testing.T) {
	relation, key := keyedSourceRelation(t)
	records := `"$db/` + workspace.RecordsName + `"`
	for _, session := range []struct {
		name   string
		labels []string
	}{
		{"no root", nil},
		{"one root", []string{"root"}},
		{"root labeled like the entry", []string{strings.TrimSuffix(workspace.RecordsName, ".db")}},
		{"root labeled like the entry in another case", []string{strings.ToUpper(strings.TrimSuffix(workspace.RecordsName, ".db"))}},
		{"root labeled with .db suffix", []string{workspace.RecordsName}},
		{"root labeled in preview namespace", []string{"preview-1"}},
	} {
		t.Run(session.name, func(t *testing.T) {
			f, private, frame, launches := recordsFixture(t, session.labels)
			names := []string{workspace.RecordsName}
			for _, e := range frame.Entries() {
				if workspace.ReservedOperand(e.Name) {
					t.Fatalf("root %q took reserved operand %q", e.Label, e.Name)
				}
				names = append(names, e.Name)
			}
			slices.Sort(names)
			entry, err := frame.Lookup(workspace.RecordsName)
			if err != nil || !entry.Records() || entry.RootID() != "" {
				t.Fatalf("records lookup %+v %v", entry, err)
			}
			for _, probe := range []struct{ script, want string }{
				{`ls "$db"`, strings.Join(names, "\n") + "\n"},
				{`stat -c '%s' ` + records, "0\n"},
				{`sqlite3 ` + records + ` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`, "7\n"},
				{`cd "$db" && sqlite3 ` + workspace.RecordsName + ` 'SELECT 19'`, "19\n"},
				{`mkdir -p nested/sub && cd nested/sub && sqlite3 "$db/` + workspace.RecordsName + `" 'SELECT 23'`, "23\n"},
			} {
				got := callComposedProgram(t, f, probe.script)
				if got.Status != 0 || got.Stdout != probe.want {
					t.Fatalf("%s: %+v", probe.script, got)
				}
			}
			for _, script := range []string{
				`sqlite3 ` + records + ` 'CREATE TABLE kept(x)'`,
				`sqlite3 ` + records + ` 'CREATE VIEW kept AS SELECT 1'`,
				`sqlite3 ` + records + ` 'SELECT 1 FROM ` + relation + ` WHERE 0'`,
			} {
				if got := callComposedProgram(t, f, script); got.Status == 0 || got.CompletedEffects != 0 {
					t.Fatalf("records entry accepted %s: %+v", script, got)
				}
			}
			for _, e := range frame.Entries() {
				root := `"$db/` + e.Name + `"`
				direct := callComposedProgram(t, f, `sqlite3 -readonly `+root+` 'SELECT count(*) FROM `+relation+`'`)
				for _, script := range []string{
					`sqlite3 -readonly ` + root + ` "ATTACH '$db/` + workspace.RecordsName + `' AS records; SELECT count(*) FROM ` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; SELECT count(*) FROM peer.` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; CREATE TEMP TABLE seen AS SELECT ` + key + ` FROM peer.` + relation + `; SELECT count(*) FROM seen JOIN peer.` + relation + ` r ON r.` + key + ` = seen.` + key + `"`,
				} {
					got := callComposedProgram(t, f, script)
					if direct.Status != 0 || got.Status != 0 || got.Stdout != direct.Stdout {
						t.Fatalf("%s: %+v, direct %+v", script, got, direct)
					}
				}
			}
			requireRecordsRefusals(t, f, launches)
			if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
				t.Fatal("records entry touched session storage", entries, err)
			}
		})
	}
}

// The records entry is one of the four additional attachments, in either
// direction.
func TestRecordsEntryCountsTowardAttachments(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"a", "b", "c", "d", "e"})
	var roots []string
	for _, e := range frame.Entries() {
		roots = append(roots, e.Name)
	}
	attach := func(names ...string) string {
		var b strings.Builder
		for i, name := range names {
			b.WriteString("ATTACH '$db/" + name + "' AS p" + string(rune('a'+i)) + "; ")
		}
		return b.String()
	}
	for _, main := range []string{roots[0], workspace.RecordsName} {
		peers := []string{workspace.RecordsName, roots[1], roots[2], roots[3], roots[4]}
		if main == workspace.RecordsName {
			peers = roots[:5]
		}
		base := `sqlite3 -readonly "$db/` + main + `" "`
		if got := callComposedProgram(t, f, base+attach(peers[:4]...)+`SELECT 4"`); got.Status != 0 || got.Stdout != "4\n" {
			t.Fatalf("four attachments from %s: %+v", main, got)
		}
		if got := callComposedProgram(t, f, base+attach(peers...)+`SELECT 5"`); got.Status == 0 || got.Stdout != "" {
			t.Fatalf("fifth attachment from %s: %+v", main, got)
		}
	}
}

func recordsFixture(t *testing.T, labels []string) (*programtest.Fixture, string, *workspace.Frame, *atomic.Int32) {
	t.Helper()
	f := newComposedProgramFixture(t)
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}}}
	var sources []projectroot.RootRef
	for i, label := range labels {
		id := "r" + string(rune('1'+i))
		dir := f.Dir
		if i > 0 {
			dir = t.TempDir()
		}
		testutil.FailErr(t, "root source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n"), 0600))
		reg.Roots = append(reg.Roots, workspace.Root{ID: id, Label: label, Variable: label, Authority: id, Visible: true})
		sources = append(sources, projectroot.RootRef{ID: id, Label: label, Path: dir, IsPrimary: i == 0})
	}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "private directory", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var launches atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		if len(sources) > 0 {
			tc.Source.Roots = sources
		}
		tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
	}
	return f, private, frame, &launches
}

// keyedSourceRelation picks a source relation with a single-column key, so a
// join on that key matches each row exactly once.
func keyedSourceRelation(t *testing.T) (string, string) {
	t.Helper()
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	for _, o := range objects {
		var keys []string
		for _, c := range o.Columns {
			if c.Key > 0 {
				keys = append(keys, c.Name)
			}
		}
		if o.Kind == schema.Graph && len(keys) == 1 {
			return o.Name, keys[0]
		}
	}
	t.Fatal("schema declares no keyed source relation")
	return "", ""
}

// The entry has the file semantics of a root entry: no raw access, no
// alternate spelling and never a device sqlite3.
func requireRecordsRefusals(t *testing.T, f *programtest.Fixture, launches *atomic.Int32) {
	t.Helper()
	name := workspace.RecordsName
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{projectpaths.DatabaseNameUnknownCode, []string{
			`sqlite3 -readonly "file:$db/` + name + `?mode=ro" 'select 5'`,
			`sqlite3 -readonly "$db/../` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/./` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/` + name + `-journal" 'select 5'`,
		}},
		{projectpaths.DatabaseOperandProtectedCode, []string{
			`cat "$db/` + name + `"`,
			`printf fail > "$db/` + name + `"`,
			`sqlite3 -readonly "$db/` + name + `" 'select 3' >> "$db/` + name + `"`,
			`cp "$db/` + name + `" copied.db`,
			`mv "$db/` + name + `" moved.db`,
			`rm "$db/` + name + `"`,
			`ln -sr "$db/` + name + `" relative-link`,
		}},
		// A root entry gives the same codes for both link forms.
		{"SURVEY_PATH_ESCAPE", []string{
			`ln -s "$db/` + name + `" linked.db`,
		}},
	} {
		for _, script := range group.scripts {
			raw, err := f.Call(t, t.Context(), script)
			requireDatabasePathRefusal(t, script, raw, err, group.code)
			if seen := f.Executions(t)["command"]; seen != "" || launches.Load() != 0 {
				t.Fatalf("%s reached external dispatch %q launches=%d", script, seen, launches.Load())
			}
		}
	}
}

// The read-only records mount coexists with writable roots across command,
// real Portable Python guest execution, narrowed access, live recovery, and a
// truly rootless session (empty Source.Roots) without widening writable authority.
func TestRecordsEntrySideBySideCommandPythonAndRecovery(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover verified guest", err)
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	defer func() { testutil.FailErr(t, "close guest", py.Close(t.Context())) }()

	ordinaryHelp, err := py.ExecuteTool(t.Context(), portablepython.ToolRequest{Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"sqlite3"}})
	testutil.FailErr(t, "ordinary sqlite3 help", err)
	if ordinaryHelp.Stdout == "" {
		t.Fatal("missing ordinary sqlite3 help")
	}

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))

	// Shared stock reach with writable command + python profile (both query and write sqlite3 modes).
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})
	ctx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs))
	writableProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}

	// Wire live OAR recovery plane helper.
	wireRecovery := func(t *testing.T, f *programtest.Fixture) *[]oar.ResolvedSteps {
		t.Helper()
		testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
		loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
		testutil.FailErr(t, "load oar", err)
		rules, err := loader.LoadEffectivePolicy()
		testutil.FailErr(t, "load policy", err)
		pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
		pipeline.EnableAnchor(oar.AnchorToolRejected)
		cfg, err := guidance.LoadHintConfigStock()
		testutil.FailErr(t, "hints", err)
		f.Runtime.Executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{
			Pipeline: pipeline,
			Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil),
		})
		t.Cleanup(func() { f.Runtime.Executor.Rejections.SetBlockPlane(nil) })
		var observed []oar.ResolvedSteps
		key := t.Name()
		oar.ActiveNextStepObservers.Store(key, oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
			if r.ID == "COMMAND_DATABASE_STOPPED" || r.ID == "COMMAND_RECORDS_READ_ONLY" {
				observed = append(observed, steps)
			}
		}))
		t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(key) })
		return &observed
	}

	runGuest := func(t *testing.T, f *programtest.Fixture, runner *portablePythonRunner, args map[string]any) portablepython.ToolResponse {
		t.Helper()
		raw, err := f.Invoke(t, ctx, "python", args, runner.Run)
		testutil.FailErr(t, "invoke python guest", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode python guest", json.Unmarshal([]byte(raw), &out))
		if out.ExitCode != 0 || !out.CleanCompletion {
			t.Fatalf("unclean python guest execution: %s", raw)
		}
		return out
	}

	// Part A: Writable roots (root.db, peer.db) beside read-only records.db across
	// command, real Portable Python guest, narrowed access, and live recovery.
	t.Run("writable-root-narrowed-and-recovery", func(t *testing.T) {
		runRecordsEntryWritableAndNarrowed(t, ctx, py, ordinaryHelp, writableProfile, wireRecovery, runGuest)
	})

	// Part B: Truly rootless session (empty Source.Roots, empty ActiveRootID, no
	// invented project root, no wider grant) across command, real Python guest,
	// guidance consistency, live recovery, and eligibility checks.
	t.Run("truly-rootless-session", func(t *testing.T) {
		runRecordsEntryTrulyRootless(t, ctx, py, ordinaryHelp, writableProfile, wireRecovery, runGuest)
	})
}

func runRecordsEntryWritableAndNarrowed(
	t *testing.T,
	ctx context.Context,
	py *portablepython.Service,
	ordinaryHelp *portablepython.ToolResponse,
	writableProfile sandbox.ToolProfile,
	wireRecovery func(*testing.T, *programtest.Fixture) *[]oar.ResolvedSteps,
	runGuest func(*testing.T, *programtest.Fixture, *portablePythonRunner, map[string]any) portablepython.ToolResponse,
) {
	f, _, frame, _ := recordsFixture(t, []string{"root", "peer"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecovery(t, f)

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + workspace.RecordsName + `"`

	// Command route: root.db is genuinely writable while records.db stays read-only.
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != "peer.db\nrecords.db\nroot.db\n" {
		t.Fatalf("command ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE VIEW saved_calls AS SELECT path, callee FROM calls'`); got.Status != 0 {
		t.Fatalf("writable root.db refused CREATE VIEW: %+v", got)
	}
	// Live recovery on records.db persistent DDL under a writable profile.
	*observed = nil
	rawRec, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "call records DDL", err)
	var recOut command.ProgramOutcome
	testutil.FailErr(t, "decode records DDL", json.Unmarshal([]byte(rawRec), &recOut))
	if recOut.Status == 0 || recOut.CompletedEffects != 0 || recOut.UncertainEffects != 0 || recOut.Refusal == nil || recOut.Refusal.Code != "COMMAND_RECORDS_READ_ONLY" || recOut.Refusal.Details["database_kind"] != string(shell.RecordsReadOnly) || len(*observed) != 0 {
		t.Fatalf("records live recovery: outcome=%+v refusal=%+v observed=%+v", recOut, recOut.Refusal, *observed)
	}
	// Live recovery on writable root.db unknown table points at calls and executes cleanly.
	*observed = nil
	rawMiss, err := f.Call(t, ctx, `sqlite3 "$db/root.db" 'SELECT * FROM missing'`)
	testutil.FailErr(t, "call missing table", err)
	var missOut command.ProgramOutcome
	testutil.FailErr(t, "decode missing table", json.Unmarshal([]byte(rawMiss), &missOut))
	if missOut.Status == 0 || missOut.CompletedEffects != 0 || missOut.Refusal == nil || missOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || missOut.Refusal.Details["database_kind"] != string(shell.UnknownObject) || len(*observed) != 1 || len((*observed)[0].Calls) != 1 {
		t.Fatalf("root live recovery: outcome=%+v refusal=%+v observed=%+v", missOut, missOut.Refusal, *observed)
	}
	recoveryCmd, _ := (*observed)[0].Calls[0].Args["command"].(string)
	if got := callComposedProgram(t, f, recoveryCmd); got.Status != 0 || !strings.Contains(got.Stdout, "calls") {
		t.Fatalf("root recovery command %q failed: %+v", recoveryCmd, got)
	}

	// Real Portable Python guest: all roots + records.db side by side.
	allCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT path, callee FROM saved_calls").fetchall() == [("main.go", "helper")]
    rdb.execute("ATTACH DATABASE ? AS rec", (str(dbdir / "records.db"),))
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
    rdb.execute("DETACH DATABASE rec")
    try:
        rdb.execute("CREATE TABLE forbidden_root(x)")
        raise AssertionError("root.db accepted write in python")
    except sqlite3.Error:
        pass
with sqlite3.connect(dbdir / "peer.db") as pdb:
    assert pdb.execute("SELECT count(*) FROM files").fetchone() == (1,)
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 19").fetchone() == (19,)
    rec.execute("CREATE TEMP TABLE t(x)")
    rec.execute("INSERT INTO t VALUES (7)")
    assert rec.execute("SELECT x FROM t").fetchone() == (7,)
    rec.execute("ATTACH DATABASE ? AS mainroot", (str(dbdir / "root.db"),))
    assert rec.execute("SELECT count(*) FROM mainroot.saved_calls").fetchone() == (1,)
    rec.execute("DETACH DATABASE mainroot")
    try:
        rec.execute("CREATE TABLE forbidden_rec(x)")
        raise AssertionError("records.db accepted write in python")
    except sqlite3.Error:
        pass
print("all-ok")
`
	if out := runGuest(t, f, runner, map[string]any{"code": allCode}); out.Stdout != "all-ok\n" {
		t.Fatalf("all-roots python guest: %+v", out)
	}
	// Help in a rooted session includes the workspace root.db example (Order[0] == root.db).
	helpAll := runGuest(t, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	if !strings.HasPrefix(helpAll.Stdout, ordinaryHelp.Stdout+"\n") || !strings.Contains(helpAll.Stdout, "root.db") {
		t.Fatalf("rooted sqlite3 help missing root.db example: %q", helpAll.Stdout)
	}

	// Narrowed access: drop peer from Source.Roots; root.db and records.db remain
	// available in the real guest while peer.db is refused.
	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = tc.Source.Roots[:1]
	}
	narrowCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 23").fetchone() == (23,)
    try:
        rec.execute("CREATE TABLE forbidden_narrow(x)")
        raise AssertionError("records.db accepted write under narrowing")
    except sqlite3.Error:
        pass
try:
    with sqlite3.connect(dbdir / "peer.db") as pdb:
        pdb.execute("SELECT count(*) FROM files").fetchall()
    raise AssertionError("narrowed guest reached peer.db")
except sqlite3.Error:
    pass
print("narrow-ok")
`
	if out := runGuest(t, f, runner, map[string]any{"code": narrowCode}); out.Stdout != "narrow-ok\n" {
		t.Fatalf("narrowed python guest: %+v", out)
	}

	// Shadow-import protection remains enforced when a workspace root exists.
	shadow := filepath.Join(f.Dir, "sqlite3.py")
	testutil.FailErr(t, "write shadow sqlite3.py", os.WriteFile(shadow, []byte("x = 1\n"), 0600))
	defer func() { _ = os.Remove(shadow) }()
	shadowTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}},
	}
	if projectpaths.WorkspaceImportAvailable(ctx, shadowTC, f.Boundary) {
		t.Fatal("WorkspaceImportAvailable allowed shadowed sqlite3.py")
	}
	if p := pythonDatabases(ctx, f.Boundary, shadowTC, []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.Dir}}, "python"); p != nil {
		t.Fatal("pythonDatabases bypassed shadow-import protection")
	}
}

func runRecordsEntryTrulyRootless(
	t *testing.T,
	ctx context.Context,
	py *portablepython.Service,
	ordinaryHelp *portablepython.ToolResponse,
	writableProfile sandbox.ToolProfile,
	wireRecovery func(*testing.T, *programtest.Fixture) *[]oar.ResolvedSteps,
	runGuest func(*testing.T, *programtest.Fixture, *portablePythonRunner, map[string]any) portablepython.ToolResponse,
) {
	f, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecovery(t, f)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = nil
		tc.Source.ActiveRootID = ""
	}

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + workspace.RecordsName + `"`

	// Command surface in truly rootless session (default cwd resolves to virtual /$db).
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != workspace.RecordsName+"\n" {
		t.Fatalf("rootless command ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 `+records+` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`); got.Status != 0 || got.Stdout != "7\n" {
		t.Fatalf("rootless command sqlite3 TEMP: %+v", got)
	}
	// Live recovery on persistent DDL in truly rootless session.
	*observed = nil
	rawDDL, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "rootless records DDL", err)
	var ddlOut command.ProgramOutcome
	testutil.FailErr(t, "decode rootless DDL", json.Unmarshal([]byte(rawDDL), &ddlOut))
	if ddlOut.Status == 0 || ddlOut.CompletedEffects != 0 || ddlOut.Refusal == nil || ddlOut.Refusal.Code != "COMMAND_RECORDS_READ_ONLY" || ddlOut.Refusal.Details["database_kind"] != string(shell.RecordsReadOnly) || len(*observed) != 0 {
		t.Fatalf("rootless live recovery: outcome=%+v refusal=%+v observed=%+v", ddlOut, ddlOut.Refusal, *observed)
	}

	// Real Portable Python guest in truly rootless session (no host roots mounted).
	rootlessCode := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as rec:
    assert rec.execute("SELECT 19").fetchone() == (19,)
    rec.execute("CREATE TEMP TABLE t(x)")
    rec.execute("INSERT INTO t VALUES (11)")
    assert rec.execute("SELECT x FROM t").fetchone() == (11,)
    try:
        rec.execute("CREATE TABLE forbidden_rootless(x)")
        raise AssertionError("rootless records.db accepted write in python")
    except sqlite3.Error:
        pass
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("rootless records.db exposed source relation")
    except sqlite3.Error:
        pass
print("rootless-ok")
`
	if out := runGuest(t, f, runner, map[string]any{"code": rootlessCode}); out.Stdout != "rootless-ok\n" {
		t.Fatalf("rootless python guest: %+v", out)
	}
	// Guidance consistency: portablepython.help sqlite3 must NOT emit a source-graph
	// calls example against records.db when no workspace root is bound.
	helpRootless := runGuest(t, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	if helpRootless.Stdout != ordinaryHelp.Stdout || strings.Contains(helpRootless.Stdout, "FROM calls") {
		t.Fatalf("rootless sqlite3 help leaked source-graph example: %q", helpRootless.Stdout)
	}

	// Eligibility check preserved: revoking python capability denies WorkspaceImportAvailable
	// and pythonDatabases even in a truly rootless session.
	noPyProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{noPyProfile} })
	rootlessTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: noRootFrame, SessionScratchDir: t.TempDir()},
	}
	if projectpaths.WorkspaceImportAvailable(ctx, rootlessTC, f.Boundary) {
		t.Fatal("WorkspaceImportAvailable bypassed DatabasePythonAllowed in rootless session")
	}
	if p := pythonDatabases(ctx, f.Boundary, rootlessTC, nil, "python"); p != nil {
		t.Fatal("pythonDatabases bypassed eligibility in rootless session")
	}

	// Rootless records mount never touches session storage.
	if entries, err := os.ReadDir(noRootPrivate); err != nil || len(entries) != 0 {
		t.Fatalf("rootless records mount wrote session storage %s: %v %v", noRootPrivate, entries, err)
	}
}

type provenanceCapture struct {
	command.ProgramProvenance
	staged []evidence.ProgramHTTPProvenance
}

func (p *provenanceCapture) StageProgramPublication(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	p.staged = append(p.staged, prov)
	return p.ProgramProvenance.StageProgramPublication(ctx, target, prov)
}

// TestF25CommandPipelineUntrustedMarkingAndScreening proves through the real
// command runtime (sqlite3 direct, sqlite3 | jq pipeline, and indirect CTE)
// that untrusted record rows with untrusted columns mark ProgramHTTPProvenance
// untrusted and undergo final-delivery secret screening, while unmarked
// controls (trusted column only, clean local row) stay unmarked.
func TestF25CommandPipelineUntrustedMarkingAndScreening(t *testing.T) {
	const syntheticSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	webSnip := "web snippet " + syntheticSecret
	localSnip := "local clean snippet"

	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})
	readers := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "web#1", SessionId: f.Session, Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &webSnip, CreatedAt: "2026-01-01T00:00:01Z"},
				{HandleId: "local#1", SessionId: f.Session, Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &localSnip, CreatedAt: "2026-01-01T00:00:02Z"},
			}, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: f.Session, LineNo: 1, Text: "web line " + syntheticSecret, RowUntrusted: true},
				}, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: f.Session, LineNo: 1, Text: "local clean line", RowUntrusted: false},
			}, nil
		},
	}

	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Host.RecordReaders = readers
	}
	spy := &provenanceCapture{ProgramProvenance: f.Runtime.Provenance}
	f.Runtime.Provenance = spy
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "token",
			Secret:         syntheticSecret,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	f.Runtime.Projector = captureprojection.New(matcher, nil)

	records := `"$db/` + workspace.RecordsName + `"`
	cases := []struct {
		name          string
		script        string
		wantSubstring string
		wantUntrusted bool
		wantScreened  bool
	}{
		{
			name:          "direct-untrusted-with-secret",
			script:        `sqlite3 ` + records + ` "SELECT text FROM observation_lines WHERE handle_id='web#1'"`,
			wantSubstring: "web line ",
			wantUntrusted: true,
			wantScreened:  true,
		},
		{
			name:          "piped-jq-mixed-trusted-and-untrusted",
			script:        `sqlite3 -json ` + records + ` "SELECT handle_id, snippet FROM observations ORDER BY handle_id" | jq -r '.[].snippet'`,
			wantSubstring: "local clean snippet",
			wantUntrusted: true,
			wantScreened:  true,
		},
		{
			name:          "indirect-cte-untrusted",
			script:        `sqlite3 ` + records + ` "WITH c AS (SELECT text FROM observation_lines WHERE handle_id='web#1') SELECT text FROM c"`,
			wantSubstring: "web line ",
			wantUntrusted: true,
			wantScreened:  true,
		},
		{
			name:          "unmarked-control-trusted-column-only",
			script:        `sqlite3 ` + records + ` "SELECT handle_id FROM observations WHERE handle_id='web#1'"`,
			wantSubstring: "web#1",
			wantUntrusted: false,
			wantScreened:  false,
		},
		{
			name:          "unmarked-control-clean-local-row",
			script:        `sqlite3 ` + records + ` "SELECT text FROM observation_lines WHERE handle_id='local#1'"`,
			wantSubstring: "local clean line",
			wantUntrusted: false,
			wantScreened:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy.staged = nil
			got := callComposedProgram(t, f, tc.script)
			if got.Status != 0 {
				t.Fatalf("%s: status=%d stderr=%q stdout=%q", tc.name, got.Status, got.Stderr, got.Stdout)
			}
			if !strings.Contains(got.Stdout, tc.wantSubstring) {
				t.Fatalf("%s: stdout=%q missing expected fetched content %q", tc.name, got.Stdout, tc.wantSubstring)
			}
			var observedUntrusted bool
			for _, p := range spy.staged {
				if p.UntrustedContent {
					observedUntrusted = true
				}
			}
			if observedUntrusted != tc.wantUntrusted {
				t.Fatalf("%s: staged ProgramHTTPProvenance.UntrustedContent=%v, want %v (staged=%+v)", tc.name, observedUntrusted, tc.wantUntrusted, spy.staged)
			}
			if tc.wantScreened && strings.Contains(got.Stdout, syntheticSecret) {
				t.Fatalf("%s: synthetic secret leaked unscreened in delivered stdout: %q", tc.name, got.Stdout)
			}
		})
	}
}

type outerCmdDeferredSettler struct {
	mu                   sync.Mutex
	reservations         map[string]shell.Reservation
	decisions            map[string]shell.SettlementOutcome
	applied              []string
	applyCalls           int
	reserveCalls         int
	deferredDuringSecond int
	applyErr             error
	applyErrOnce         bool
}

func (s *outerCmdDeferredSettler) key(r shell.CommitReceipt) string {
	return fmt.Sprintf("%s|%d", r.OperationID, r.Ordinal)
}

func (s *outerCmdDeferredSettler) LookupDecision(_ context.Context, r shell.CommitReceipt) (shell.SettlementOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, ok := s.decisions[s.key(r)]
	return out, ok, nil
}

func (s *outerCmdDeferredSettler) Approve(context.Context, shell.CommitReceipt, []shell.StagedMutation) error {
	return nil
}

func (s *outerCmdDeferredSettler) ReserveAndValidate(_ context.Context, r shell.CommitReceipt, muts []shell.StagedMutation) (shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserveCalls++
	if s.reserveCalls == 2 {
		s.deferredDuringSecond = s.applyCalls
	}
	res := shell.Reservation{
		Receipt:    r,
		Phase:      shell.ReservationPrepared,
		Deferred:   muts,
		CommitDone: true,
	}
	s.reservations[s.key(r)] = res
	return res, nil
}

func (s *outerCmdDeferredSettler) CommitReservation(_ context.Context, r shell.CommitReceipt) (shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.reservations[s.key(r)]
	res.Phase = shell.ReservationCommitted
	s.reservations[s.key(r)] = res
	return res, nil
}

func (s *outerCmdDeferredSettler) ApplyCommit(_ context.Context, r shell.Reservation) (shell.SettlementOutcome, error) {
	return shell.SettlementOutcome{Receipt: r.Receipt, Status: "applied", CommitDone: true, DeferredDone: r.DeferredDone}, nil
}

func (s *outerCmdDeferredSettler) ApplyDeferred(_ context.Context, r shell.Reservation) (shell.SettlementOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applyErr != nil {
		err := s.applyErr
		if s.applyErrOnce {
			s.applyErr = nil
		}
		return shell.SettlementOutcome{Receipt: r.Receipt, Status: "pending", CommitDone: true, DeferredDone: false}, err
	}
	s.applyCalls++
	for _, m := range r.Deferred {
		name, _ := m.Values["name"].(string)
		s.applied = append(s.applied, name)
	}
	out := shell.SettlementOutcome{Receipt: r.Receipt, Status: "applied", CommitDone: true, DeferredDone: true}
	s.decisions[s.key(r.Receipt)] = out
	delete(s.reservations, s.key(r.Receipt))
	return out, nil
}

func (s *outerCmdDeferredSettler) ListAbandonedReservations(_ context.Context, scope shell.RecoveryScope) ([]shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []shell.Reservation
	for _, r := range s.reservations {
		if scope.SessionID != "" && r.Receipt.SessionID != scope.SessionID {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *outerCmdDeferredSettler) ClaimReservation(_ context.Context, receipt shell.CommitReceipt, scope shell.RecoveryScope) (shell.Reservation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.key(receipt)
	r, ok := s.reservations[k]
	if !ok {
		return shell.Reservation{}, false, nil
	}
	r.ClaimOwner = scope.OwnerID
	r.ClaimFence = scope.Fence
	s.reservations[k] = r
	return r, true, nil
}

func (s *outerCmdDeferredSettler) HasCommitWitness(_ context.Context, _ shell.CommitReceipt) (bool, error) {
	return false, nil
}

func (s *outerCmdDeferredSettler) RecordRecoveryFailureAndRelease(_ context.Context, r shell.Reservation, out shell.SettlementOutcome, _ error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decisions[s.key(r.Receipt)] = out
	delete(s.reservations, s.key(r.Receipt))
	return nil
}

func (s *outerCmdDeferredSettler) ReleaseReservation(_ context.Context, r shell.CommitReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reservations, s.key(r))
	return nil
}

// TestCommandOuterInvocationSettlesTwoSQLiteProgramsAfterLaterError proves that
// in a real multi-program command (`sqlite3 ... && sqlite3 ... && false`),
// deferred invocation_end requests do not settle when the first sqlite3 returns
// and instead settle once at outer command completion even after a later error.
func TestCommandOuterInvocationSettlesTwoSQLiteProgramsAfterLaterError(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})
	settler := &outerCmdDeferredSettler{
		reservations: map[string]shell.Reservation{},
		decisions:    map[string]shell.SettlementOutcome{},
	}
	var seq int
	minter := func(context.Context, string, string) (any, error) {
		seq++
		return fmt.Sprintf("cmd-res-%d", seq), nil
	}
	spec := recordrelations.WriteSpec{
		Relation:      recordrelations.HostResources,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert},
		HostColumns:   []string{"id"},
		PermanentRows: true,
		IDColumn:      "id",
		Defaults:      map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
		Settles:       recordrelations.SettleInvocationEnd,
		Effect:        recordrelations.EffectHostState,
	}
	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			HostResources: func(context.Context, recordrelations.Request) ([]recordrelations.HostResourcesRow, error) {
				return nil, nil
			},
		}
		tc.Host.RecordRequests = &shell.RecordRequestHost{
			SessionID:          f.Session,
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"host_resources": spec},
			IDMinter:           minter,
			RequestSettler:     settler,
		}
	}

	records := `"$db/` + workspace.RecordsName + `"`
	script := `sqlite3 ` + records + ` "INSERT INTO host_resources(name) VALUES ('cmd-1')" && sqlite3 ` + records + ` "INSERT INTO host_resources(name) VALUES ('cmd-2')" && false`
	got := callComposedProgram(t, f, script)
	if got.Status == 0 {
		t.Fatalf("expected non-zero status from trailing false, got status=%d stdout=%q stderr=%q", got.Status, got.Stdout, got.Stderr)
	}
	if settler.reserveCalls != 2 {
		t.Fatalf("reserveCalls=%d, want 2", settler.reserveCalls)
	}
	if settler.deferredDuringSecond != 0 {
		t.Fatalf("first sqlite3 settled invocation_end prematurely before second sqlite3 ran: %d", settler.deferredDuringSecond)
	}
	if settler.applyCalls != 2 || strings.Join(settler.applied, ",") != "cmd-1,cmd-2" {
		t.Fatalf("outer command completion settlement: calls=%d applied=%v, want 2 [cmd-1,cmd-2]", settler.applyCalls, settler.applied)
	}
}

// TestCommandOuterInvocationSurfacesFailedSettlementAndRecoversOnce proves that
// a failed SettleInvocationEnd at outer command completion is surfaced through
// both the command result error and OnInvocationEnd, leaves the durable
// reservation intact, and startup recovery applies it exactly once.
func TestCommandOuterInvocationSurfacesFailedSettlementAndRecoversOnce(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})
	settleFail := errors.New("deferred service temporarily unavailable")
	settler := &outerCmdDeferredSettler{
		reservations: map[string]shell.Reservation{},
		decisions:    map[string]shell.SettlementOutcome{},
		applyErr:     settleFail,
		applyErrOnce: true,
	}
	var seq int
	minter := func(context.Context, string, string) (any, error) {
		seq++
		return fmt.Sprintf("cmd-fail-%d", seq), nil
	}
	spec := recordrelations.WriteSpec{
		Relation:      recordrelations.HostResources,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert},
		HostColumns:   []string{"id"},
		PermanentRows: true,
		IDColumn:      "id",
		Defaults:      map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
		Settles:       recordrelations.SettleInvocationEnd,
		Effect:        recordrelations.EffectHostState,
	}
	var observedErr error
	var observedOutcomes []shell.SettlementOutcome
	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			HostResources: func(context.Context, recordrelations.Request) ([]recordrelations.HostResourcesRow, error) {
				return nil, nil
			},
		}
		tc.Host.RecordRequests = &shell.RecordRequestHost{
			SessionID:          f.Session,
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"host_resources": spec},
			IDMinter:           minter,
			RequestSettler:     settler,
			OnInvocationEnd: func(outcomes []shell.SettlementOutcome, err error) {
				observedOutcomes = append(observedOutcomes, outcomes...)
				observedErr = err
			},
		}
	}

	records := `"$db/` + workspace.RecordsName + `"`
	script := `sqlite3 ` + records + ` "INSERT INTO host_resources(name) VALUES ('cmd-fail-1')" && false`
	_, callErr := f.Call(t, t.Context(), script)
	if !errors.Is(callErr, settleFail) {
		t.Fatalf("command call must surface failed SettleInvocationEnd: err=%v, want %v", callErr, settleFail)
	}
	if !errors.Is(observedErr, settleFail) || len(observedOutcomes) != 1 || observedOutcomes[0].DeferredDone {
		t.Fatalf("OnInvocationEnd did not observe pending/failed settlement: err=%v outcomes=%+v", observedErr, observedOutcomes)
	}
	if settler.applyCalls != 0 || len(settler.reservations) != 1 {
		t.Fatalf("failed settlement must keep durable reservation unapplied: applyCalls=%d reservations=%d", settler.applyCalls, len(settler.reservations))
	}

	// Simulate restart and startup recovery: applies exactly once.
	reports, recErr := shell.RecoverReservations(t.Context(), settler, settler, shell.RecoveryScope{
		SessionID: f.Session,
		OwnerID:   "boot-2",
		Fence:     "fence-1",
	})
	if recErr != nil || len(reports) != 1 || reports[0].Outcome.Status != "applied" {
		t.Fatalf("startup recovery after failed command settlement: reports=%+v err=%v", reports, recErr)
	}
	if settler.applyCalls != 1 || strings.Join(settler.applied, ",") != "cmd-fail-1" {
		t.Fatalf("recovery applied=%v calls=%d, want [cmd-fail-1] 1", settler.applied, settler.applyCalls)
	}
	// Repeated recovery applies nothing twice.
	reports2, recErr2 := shell.RecoverReservations(t.Context(), settler, settler, shell.RecoveryScope{
		SessionID: f.Session,
		OwnerID:   "boot-3",
		Fence:     "fence-2",
	})
	if recErr2 != nil || len(reports2) != 0 || settler.applyCalls != 1 {
		t.Fatalf("repeated recovery duplicated work: reports=%+v err=%v calls=%d", reports2, recErr2, settler.applyCalls)
	}
}
