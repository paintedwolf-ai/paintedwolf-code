package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// The records entry is in every frame, whatever roots it holds. It resolves
// by mount identity, keeps only TEMP objects and never touches session storage.
func TestRecordsEntryInEveryFrame(t *testing.T) {
	relation, key := keyedSourceRelation(t)
	records := `"$db/` + recordrelations.RecordsName + `"`
	for _, session := range []struct {
		name   string
		labels []string
	}{
		{"no root", nil},
		{"one root", []string{"root"}},
		{"root labeled like the entry", []string{strings.TrimSuffix(recordrelations.RecordsName, ".db")}},
		{"root labeled like the entry in another case", []string{strings.ToUpper(strings.TrimSuffix(recordrelations.RecordsName, ".db"))}},
		{"root labeled with .db suffix", []string{recordrelations.RecordsName}},
		{"root labeled in preview namespace", []string{"preview-1"}},
	} {
		t.Run(session.name, func(t *testing.T) {
			f, private, frame, launches := recordsFixture(t, session.labels)
			names := []string{recordrelations.RecordsName}
			for _, e := range frame.Entries() {
				if strings.EqualFold(e.Name, workspace.RecordsName) {
					t.Fatalf("root %q took reserved operand %q", e.Label, e.Name)
				}
				names = append(names, e.Name)
			}
			slices.Sort(names)
			entry, err := frame.Lookup(recordrelations.RecordsName)
			if err != nil || !entry.Records() || entry.RootID() != "" {
				t.Fatalf("records lookup %+v %v", entry, err)
			}
			for _, probe := range []struct{ script, want string }{
				{`ls "$db"`, strings.Join(names, "\n") + "\n"},
				{`stat -c '%s' ` + records, "0\n"},
				{`sqlite3 ` + records + ` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`, "7\n"},
				{`cd "$db" && sqlite3 ` + recordrelations.RecordsName + ` 'SELECT 19'`, "19\n"},
				{`mkdir -p nested/sub && cd nested/sub && sqlite3 "$db/` + recordrelations.RecordsName + `" 'SELECT 23'`, "23\n"},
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
					`sqlite3 -readonly ` + root + ` "ATTACH '$db/` + recordrelations.RecordsName + `' AS records; SELECT count(*) FROM ` + relation + `"`,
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
	for _, main := range []string{roots[0], recordrelations.RecordsName} {
		peers := []string{recordrelations.RecordsName, roots[1], roots[2], roots[3], roots[4]}
		if main == recordrelations.RecordsName {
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

func recordsFixture(t *testing.T, labels []string, toolsEnabled ...string) (*programtest.Fixture, string, *workspace.Frame, *atomic.Int32) {
	t.Helper()
	f := newComposedProgramFixture(t, toolsEnabled...)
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
		tc.Source.RecordViewProcess = func(osprocess.Incarnation) error { launches.Add(1); return nil }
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
	name := recordrelations.RecordsName
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{policycode.CommandDatabaseNameUnknown.String(), []string{
			`sqlite3 -readonly "file:$db/` + name + `?mode=ro" 'select 5'`,
			`sqlite3 -readonly "$db/../` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/./` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/` + name + `-journal" 'select 5'`,
		}},
		{policycode.CommandDatabaseOperandProtected.String(), []string{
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
			programtest.RequirePathRefusal(t, script, raw, err, group.code)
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
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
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
	programs := promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})
	ctx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs))
	writableProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}

	t.Run("writable-root-narrowed-and-recovery", func(t *testing.T) {
		verifyWritableRootAndNarrowedRecords(t, ctx, py, writableProfile, ordinaryHelp.Stdout)
	})
	t.Run("truly-rootless-session", func(t *testing.T) {
		verifyTrulyRootlessRecords(t, ctx, py, writableProfile, ordinaryHelp.Stdout)
	})
	t.Run("rootless-with-attachment-resolver", func(t *testing.T) {
		verifyRootlessWithAttachmentResolver(t, ctx, writableProfile)
	})
}

func wireRecordsRecovery(t *testing.T, f *programtest.Fixture) *[]oar.ResolvedSteps {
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

// requireRecordsReadOnly checks that a write to host records was refused for
// that reason, changed nothing and offered no call to repeat it.
func requireRecordsReadOnly(t *testing.T, what string, out command.ProgramOutcome, observed []oar.ResolvedSteps) {
	t.Helper()
	if out.Status == 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.Refusal == nil || out.Refusal.Code != policycode.CommandRecordsReadOnly.String() || out.Refusal.Details["records_write_target"] != "forbidden" {
		t.Fatalf("%s: outcome=%+v refusal=%+v", what, out, out.Refusal)
	}
	for _, steps := range observed {
		if len(steps.Calls) != 0 {
			t.Fatalf("%s offered %+v", what, steps.Calls)
		}
	}
}

func runRecordsGuest(t *testing.T, ctx context.Context, f *programtest.Fixture, runner *portablePythonRunner, args map[string]any) portablepython.ToolResponse {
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

func verifyWritableRootAndNarrowedRecords(t *testing.T, ctx context.Context, py *portablepython.Service, writableProfile sandbox.ToolProfile, ordinaryHelp string) {
	t.Helper()
	f, _, frame, _ := recordsFixture(t, []string{"root", "peer"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + recordrelations.RecordsName + `"`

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
	requireRecordsReadOnly(t, "records live recovery", recOut, *observed)
	// Live recovery on writable root.db unknown table points at calls and executes cleanly.
	*observed = nil
	rawMiss, err := f.Call(t, ctx, `sqlite3 "$db/root.db" 'SELECT * FROM missing'`)
	testutil.FailErr(t, "call missing table", err)
	var missOut command.ProgramOutcome
	testutil.FailErr(t, "decode missing table", json.Unmarshal([]byte(rawMiss), &missOut))
	if missOut.Status == 0 || missOut.CompletedEffects != 0 || missOut.Refusal == nil || missOut.Refusal.Code != policycode.CommandDatabaseStopped.String() || missOut.Refusal.Details["database_reason"] != string(shell.UnknownObject) || len(*observed) != 1 || len((*observed)[0].Calls) != 1 {
		t.Fatalf("root live recovery: outcome=%+v refusal=%+v observed=%+v", missOut, missOut.Refusal, *observed)
	}
	recoveryCmd, _ := (*observed)[0].Calls[0].Args["command"].(string)
	if got := callComposedProgram(t, f, recoveryCmd); got.Status != 0 || !strings.Contains(got.Stdout, "calls") {
		t.Fatalf("root recovery command %q failed: %+v", recoveryCmd, got)
	}

	// Host-boundary check: all visible roots + records.db are authorized in order.
	allTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
	}
	f.Configure(&allTC)
	allRoots := make([]pythondocuments.HostRootConfig, 0, len(allTC.Source.Roots))
	for _, r := range allTC.Source.Roots {
		allRoots = append(allRoots, pythondocuments.HostRootConfig{ID: r.ID, Dir: r.Path})
	}
	allProvider := pythonDatabases(ctx, f.Boundary, allTC, allRoots, "python", true)
	if allProvider == nil {
		t.Fatal("all-roots host boundary returned nil provider")
	}
	allDBs := allProvider(ctx, "all-boundary-check")
	testutil.FailErr(t, "all-roots host boundary", allDBs.Fault)
	if !slices.Equal(allDBs.Order, []string{"root.db", "peer.db", recordrelations.RecordsName}) {
		t.Fatalf("all-roots host boundary order: %+v", allDBs.Order)
	}
	if !allDBs.Writable["root.db"] || !allDBs.Writable["peer.db"] || allDBs.Writable[workspace.RecordsName] {
		t.Fatalf("writable databases: %v", allDBs.Writable)
	}
	// A request to write the records still gets a private read-only view.
	lease, err := allDBs.Broker.Open(ctx, allDBs.Roots[workspace.RecordsName], false)
	testutil.FailErr(t, "open records for writing", err)
	if !lease.Records || !lease.ReadOnly || !lease.Memory || lease.Source != nil {
		t.Fatalf("records lease widened authority: %+v", lease)
	}
	testutil.FailErr(t, "close records lease", lease.Close())

	// Real Portable Python guest: all roots + records.db side by side with exact
	// typed sqlite3.DatabaseError codes, no-effect checks, and structured refusal counts.
	allCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT path, callee FROM saved_calls").fetchall() == [("main.go", "helper")]
    rdb.execute("ATTACH DATABASE ? AS rec", (str(dbdir / "records.db"),))
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
    rdb.execute("DETACH DATABASE rec")
    rdb.execute("CREATE TABLE made_in_python(x)")
    assert rdb.execute("SELECT name FROM sqlite_master WHERE name = 'made_in_python'").fetchall() == [("made_in_python",)]
with sqlite3.connect(dbdir / "peer.db") as pdb:
    assert pdb.execute("SELECT count(*) FROM files").fetchone() == (1,)
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 19").fetchone() == (19,)
    rec.execute("CREATE TEMP TABLE t(x)")
    rec.execute("INSERT INTO t VALUES (7)")
    rec.commit()
    assert rec.execute("SELECT x FROM t").fetchone() == (7,)
    rec.execute("ATTACH DATABASE ? AS mainroot", (str(dbdir / "root.db"),))
    assert rec.execute("SELECT count(*) FROM mainroot.saved_calls").fetchone() == (1,)
    rec.execute("DETACH DATABASE mainroot")
    try:
        rec.execute("CREATE TABLE forbidden_rec(x)")
        raise AssertionError("records.db accepted write in python")
    except sqlite3.DatabaseError as err:
        assert getattr(err, "host_code", "") == "COMMAND_RECORDS_READ_ONLY", repr(err)
    assert rec.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_rec'").fetchall() == []
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("records.db exposed source relation in python")
    except sqlite3.DatabaseError as err:
        assert getattr(err, "host_code", "") == "COMMAND_DATABASE_STOPPED", repr(err)
print("all-ok")
`
	if out := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": allCode}); out.Stdout != "all-ok\n" || out.Workspace.Partial != 0 || out.Workspace.Refused != 2 {
		t.Fatalf("all-roots python guest: %+v", out)
	}
	// Behavioral help evidence in a rooted session: execute the emitted Python
	// example block and verify its connection header actually opens root.db.
	helpAll := runRecordsGuest(t, ctx, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	managedHelp, ok := strings.CutPrefix(helpAll.Stdout, ordinaryHelp+"\n")
	if !ok {
		t.Fatalf("rooted sqlite3 help did not append workspace guidance after ordinary help")
	}
	helpHeader := programtest.PythonHeader(t, managedHelp)
	helpBlocks := programtest.CodeBlocks(t, managedHelp)["python"]
	if helpHeader == "" {
		t.Fatalf("rooted sqlite3 help has no executable Python block: %q", managedHelp)
	}
	for _, block := range helpBlocks {
		if execHelp := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": block}); !execHelp.CleanCompletion || execHelp.Workspace.Partial != 0 || execHelp.Workspace.Refused != 0 || execHelp.Workspace.Statements == 0 {
			t.Fatalf("rooted sqlite3 help example did not execute cleanly: %+v\n%s", execHelp, block)
		}
	}
	helpProbe := helpHeader + "\n    assert db.execute(\"SELECT path, callee FROM saved_calls\").fetchall() == [(\"main.go\", \"helper\")]\nprint(\"help-root-ok\")\n"
	if probeOut := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": helpProbe}); probeOut.Stdout != "help-root-ok\n" || probeOut.Workspace.Partial != 0 || probeOut.Workspace.Refused != 0 {
		t.Fatalf("rooted sqlite3 help connection did not open root.db: %+v", probeOut)
	}

	verifyNarrowedAndShadowedRecords(t, ctx, f, frame, runner, allRoots)
}

func verifyNarrowedAndShadowedRecords(t *testing.T, ctx context.Context, f *programtest.Fixture, frame *workspace.Frame, runner *portablePythonRunner, allRoots []pythondocuments.HostRootConfig) {
	t.Helper()
	// Narrowed access: drop peer from Source.Roots; root.db and records.db remain
	// available at the host boundary and in the real guest while peer.db is omitted
	// from permitted roots and refused with typed error on both connect and ATTACH.
	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = tc.Source.Roots[:1]
	}
	narrowTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
	}
	f.Configure(&narrowTC)
	narrowProvider := pythonDatabases(ctx, f.Boundary, narrowTC, allRoots[:1], "python", true)
	if narrowProvider == nil {
		t.Fatal("narrowed host boundary returned nil provider")
	}
	narrowDBs := narrowProvider(ctx, "narrow-boundary-check")
	testutil.FailErr(t, "narrowed host boundary", narrowDBs.Fault)
	if !slices.Equal(narrowDBs.Order, []string{"root.db", recordrelations.RecordsName}) || narrowDBs.Roots["peer.db"] != "" {
		t.Fatalf("narrowed host boundary order/roots: %+v %+v", narrowDBs.Order, narrowDBs.Roots)
	}
	narrowCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
    rdb.execute("INSERT INTO made_in_python VALUES (1)")
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 23").fetchone() == (23,)
    try:
        rec.execute("CREATE TABLE forbidden_narrow(x)")
        raise AssertionError("records.db accepted write under narrowing")
    except sqlite3.DatabaseError as err:
        assert getattr(err, "host_code", "") == "COMMAND_RECORDS_READ_ONLY", repr(err)
    assert rec.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_narrow'").fetchall() == []
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("records.db exposed source relation under narrowing")
    except sqlite3.DatabaseError as err:
        assert getattr(err, "host_code", "") == "COMMAND_DATABASE_STOPPED", repr(err)
    try:
        rec.execute("ATTACH DATABASE ? AS peer", (str(dbdir / "peer.db"),))
        raise AssertionError("narrowed guest attached peer.db")
    except sqlite3.DatabaseError as err:
        assert getattr(err, "host_code", "") == "COMMAND_DATABASE_NAME_UNKNOWN", repr(err)
try:
    with sqlite3.connect(dbdir / "peer.db") as pdb:
        pdb.execute("SELECT count(*) FROM files").fetchall()
    raise AssertionError("narrowed guest reached peer.db")
except sqlite3.DatabaseError as err:
    assert getattr(err, "host_code", "") == "COMMAND_DATABASE_NAME_UNKNOWN", repr(err)
print("narrow-ok")
`
	if out := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": narrowCode}); out.Stdout != "narrow-ok\n" || out.Workspace.Partial != 0 || out.Workspace.Refused != 4 {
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
	if p := pythonDatabases(ctx, f.Boundary, shadowTC, []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.Dir}}, "python", true); p != nil {
		t.Fatal("pythonDatabases bypassed shadow-import protection")
	}
}

func verifyTrulyRootlessRecords(t *testing.T, ctx context.Context, py *portablepython.Service, writableProfile sandbox.ToolProfile, ordinaryHelp string) {
	t.Helper()
	f, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	writableProfile.Records = []recordrelations.Kind{"session"}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = nil
		tc.Source.ActiveRootID = ""
		tc.Host.RecordReaders = &recordrelations.Readers{
			Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
				return []recordrelations.MessagesRow{{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-01-01T00:00:00Z", Body: "kept"}}, nil, nil
			},
		}
	}

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + recordrelations.RecordsName + `"`

	// Command surface in truly rootless session (default cwd resolves to virtual /$db).
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != recordrelations.RecordsName+"\n" {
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
	requireRecordsReadOnly(t, "rootless live recovery", ddlOut, *observed)

	// Python code starts in the session scratch folder and reads the records.
	code := `import os, sqlite3
with sqlite3.connect(os.path.join(os.environ["db"], "records.db")) as con:
    print(con.execute("SELECT message_id, body FROM messages").fetchall())
`
	if got := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": code}); got.Stdout != "[('m1', 'kept')]\n" {
		t.Fatalf("records read from Python without a folder: %+v", got)
	}
	// Structured guidance consistency: without a workspace root, a run is
	// given only records.db, and portablepython.help sqlite3 emits only the
	// ordinary manifest help.
	rootlessHelpTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: noRootFrame, SessionScratchDir: t.TempDir()},
	}
	req, _ := buildPortablePythonRequest(ctx, f.Boundary, pythonhttp.HTTPAuthority{}, nil, rootlessHelpTC, "python", true)
	if req.Databases.Open == nil {
		t.Fatal("a chat without folders cannot open its records")
	}
	rootlessDBs := req.Databases.Open(ctx, "rootless-boundary-check")
	testutil.FailErr(t, "rootless host boundary", rootlessDBs.Fault)
	if !slices.Equal(rootlessDBs.Order, []string{recordrelations.RecordsName}) {
		t.Fatalf("rootless host boundary order: %+v", rootlessDBs.Order)
	}
	helpRootless := runRecordsGuest(t, ctx, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	if helpRootless.Stdout != ordinaryHelp {
		t.Fatalf("rootless sqlite3 help appended workspace guidance: got %d bytes, want ordinary %d bytes", len(helpRootless.Stdout), len(ordinaryHelp))
	}

	// Eligibility check preserved: revoking python capability denies WorkspaceImportAvailable
	// and pythonDatabases even in a truly rootless session.
	noPyProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{noPyProfile} })
	if projectpaths.WorkspaceImportAvailable(ctx, rootlessHelpTC, f.Boundary) {
		t.Fatal("WorkspaceImportAvailable bypassed DatabasePythonAllowed in rootless session")
	}
	if p := pythonDatabases(ctx, f.Boundary, rootlessHelpTC, nil, "python", true); p != nil {
		t.Fatal("pythonDatabases bypassed eligibility in rootless session")
	}

	// Rootless records mount never touches session storage.
	if entries, err := os.ReadDir(noRootPrivate); err != nil || len(entries) != 0 {
		t.Fatalf("rootless records mount wrote session storage %s: %v %v", noRootPrivate, entries, err)
	}
}

// Verify execution and live OAR recovery when visible roots are empty and
// ResolveProtectedAttachment is installed (as production toolcontext does from
// base project roots): default scratch, explicit database cwd, and a lookalike
// host directory ending in /@db.
func verifyRootlessWithAttachmentResolver(t *testing.T, ctx context.Context, writableProfile sandbox.ToolProfile) {
	t.Helper()
	f, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = nil
		tc.Source.ActiveRootID = ""
		tc.Files.ResolveProtectedAttachment = func(_ context.Context, name string) (string, error) {
			path, _, err := projectpaths.ResolveProtectedAttachmentPath(nil, name, false)
			return path, err
		}
	}

	records := `"$db/` + recordrelations.RecordsName + `"`

	// 1. Default cwd (empty -> @scratch): execution and live OAR recovery both succeed.
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != recordrelations.RecordsName+"\n" {
		t.Fatalf("rootless+resolver default scratch ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 `+records+` 'SELECT 19'`); got.Status != 0 || got.Stdout != "19\n" {
		t.Fatalf("rootless+resolver default scratch sqlite3: %+v", got)
	}
	*observed = nil
	rawScratchDDL, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "rootless+resolver default scratch DDL", err)
	var scratchDDLOut command.ProgramOutcome
	testutil.FailErr(t, "decode rootless+resolver scratch DDL", json.Unmarshal([]byte(rawScratchDDL), &scratchDDLOut))
	requireRecordsReadOnly(t, "rootless+resolver scratch live recovery", scratchDDLOut, *observed)

	// 2. Explicit database cwd ("$db"): execution and live OAR recovery both succeed.
	rawDBExec, err := f.CallArgs(t, ctx, map[string]any{"command": `sqlite3 ` + recordrelations.RecordsName + ` 'SELECT 29'`, "cwd": "$db"})
	testutil.FailErr(t, "rootless+resolver explicit $db cwd sqlite3", err)
	var dbExecOut command.ProgramOutcome
	testutil.FailErr(t, "decode explicit $db cwd sqlite3", json.Unmarshal([]byte(rawDBExec), &dbExecOut))
	if dbExecOut.Status != 0 || dbExecOut.Stdout != "29\n" {
		t.Fatalf("rootless+resolver explicit $db cwd sqlite3: %+v", dbExecOut)
	}
	*observed = nil
	rawDBDDL, err := f.CallArgs(t, ctx, map[string]any{"command": `sqlite3 ` + recordrelations.RecordsName + ` 'CREATE TABLE forbidden(x)'`, "cwd": "$db"})
	testutil.FailErr(t, "rootless+resolver explicit $db cwd DDL", err)
	var dbDDLOut command.ProgramOutcome
	testutil.FailErr(t, "decode explicit $db cwd DDL", json.Unmarshal([]byte(rawDBDDL), &dbDDLOut))
	requireRecordsReadOnly(t, "rootless+resolver explicit $db live recovery", dbDDLOut, *observed)

	// 3. Lookalike host directory ending in /@db is refused before program execution (PROJECT_HAS_NO_ROOTS).
	lookalike := filepath.Join(t.TempDir(), "@"+noRootFrame.Namespace())
	testutil.FailErr(t, "mkdir lookalike", os.MkdirAll(lookalike, 0o700))
	rawLookalike, err := f.CallArgs(t, ctx, map[string]any{"command": `ls`, "cwd": lookalike})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ProjectHasNoRoots || rawLookalike != "" {
		t.Fatalf("lookalike cwd %q: raw=%q err=%v, want PROJECT_HAS_NO_ROOTS rejection", lookalike, rawLookalike, err)
	}

	if entries, err := os.ReadDir(noRootPrivate); err != nil || len(entries) != 0 {
		t.Fatalf("rootless+resolver records mount wrote session storage %s: %v %v", noRootPrivate, entries, err)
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

// TestCommandPipelineUntrustedMarkingAndScreening proves through the real
// command runtime (sqlite3 direct, sqlite3 | jq pipeline, and indirect CTE)
// that untrusted record rows with untrusted columns mark ProgramHTTPProvenance
// untrusted and undergo final-delivery secret screening, while unmarked
// controls (trusted column only, clean local row) stay unmarked.
func TestCommandPipelineUntrustedMarkingAndScreening(t *testing.T) {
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
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "web#1", SessionId: f.Session, Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &webSnip, CreatedAt: "2026-01-01T00:00:01Z"},
				{HandleId: "local#1", SessionId: f.Session, Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &localSnip, CreatedAt: "2026-01-01T00:00:02Z"},
			}, nil, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: f.Session, LineNo: 1, Text: "web line " + syntheticSecret, RowUntrusted: true},
				}, nil, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: f.Session, LineNo: 1, Text: "local clean line", RowUntrusted: false},
			}, nil, nil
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

	records := `"$db/` + recordrelations.RecordsName + `"`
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

// Refused record queries must target the database that actually failed (direct
// records.db, attached records.db, direct folder DB, or another attached folder
// DB), and a wrong-type optional argument must report a type error naming the
// column rather than a missing-value error with an example that omits it.
func TestRecordsRecoveryTargetsFailedDatabaseAndWrongTypeArgument(t *testing.T) {
	f, ctx, frame, observed := recordsRecoveryFixture(t)
	alpha, beta := recordsEntry(t, frame, "alpha"), recordsEntry(t, frame, "beta")
	alphaOp := `"$db/` + alpha.Name + `"`
	betaOp := `"$db/` + beta.Name + `"`
	recordsOp := `"$db/` + workspace.RecordsName + `"`

	for _, tc := range []struct {
		name          string
		script        string
		wantDiscovery string
		wantRelation  string
		wantRequired  string
		wantWrongType bool
		wantExample   bool
	}{
		{
			name:          "direct records.db",
			script:        `sqlite3 ` + recordsOp + ` "SELECT * FROM observation_lines"`,
			wantDiscovery: recordsOp,
			wantRelation:  "observation_lines",
			wantRequired:  "handle_id",
			wantExample:   true,
		},
		{
			name:          "attached records.db from folder db",
			script:        `sqlite3 -readonly ` + alphaOp + ` "ATTACH '$db/` + workspace.RecordsName + `' AS rec; SELECT * FROM rec.observation_lines"`,
			wantDiscovery: recordsOp,
			wantRelation:  "observation_lines",
			wantRequired:  "handle_id",
			wantExample:   true,
		},
		{
			name:          "direct folder db",
			script:        `sqlite3 -readonly ` + alphaOp + ` "SELECT * FROM source_diff"`,
			wantDiscovery: alphaOp,
			wantRelation:  "source_diff",
			wantRequired:  "path",
			wantExample:   true,
		},
		{
			name:          "attached second folder db from first folder db",
			script:        `sqlite3 -readonly ` + alphaOp + ` "ATTACH '$db/` + beta.Name + `' AS other; SELECT * FROM other.source_diff"`,
			wantDiscovery: betaOp,
			wantRelation:  "source_diff",
			wantRequired:  "path",
			wantExample:   true,
		},
		{
			name:          "wrong-type optional argument",
			script:        `sqlite3 -readonly ` + alphaOp + ` "SELECT * FROM scan_comparison('scan-1', 7)"`,
			wantDiscovery: alphaOp,
			wantRelation:  "scan_comparison",
			wantRequired:  "old_scan_id",
			wantWrongType: true,
			wantExample:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*observed = nil
			raw, err := f.Call(t, ctx, tc.script)
			testutil.FailErr(t, tc.name+" call", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, tc.name+" decode", json.Unmarshal([]byte(raw), &out))
			if out.Status == 0 || out.Refusal == nil {
				t.Fatalf("%s: expected refusal, got outcome=%+v", tc.name, out)
			}
			if out.Refusal.Code != policycode.CommandRecordsFilterRequired.String() {
				t.Fatalf("%s: refusal code = %q, want %q (refusal=%+v)", tc.name, out.Refusal.Code, policycode.CommandRecordsFilterRequired, out.Refusal)
			}
			if gotReq, _ := out.Refusal.Details["records_required"].(string); gotReq != tc.wantRequired {
				t.Fatalf("%s: records_required = %q, want %q", tc.name, gotReq, tc.wantRequired)
			}
			gotWrongType, _ := out.Refusal.Details["records_wrong_type"].(bool)
			if gotWrongType != tc.wantWrongType {
				t.Fatalf("%s: records_wrong_type = %v, want %v (details=%+v)", tc.name, gotWrongType, tc.wantWrongType, out.Refusal.Details)
			}
			gotExample, _ := out.Refusal.Details["records_example"].(string)
			if (gotExample != "") != tc.wantExample {
				t.Fatalf("%s: records_example = %q, want non-empty=%v", tc.name, gotExample, tc.wantExample)
			}
			if tc.wantWrongType {
				if len(*observed) > 0 && len((*observed)[0].Calls) != 0 {
					t.Fatalf("%s: wrong-type optional argument offered next-step calls %+v, want none", tc.name, (*observed)[0].Calls)
				}
				return
			}
			if len(*observed) != 1 || len((*observed)[0].Calls) != 1 {
				t.Fatalf("%s: observed next steps = %+v, want 1 command", tc.name, *observed)
			}
			cmd, _ := (*observed)[0].Calls[0].Args["command"].(string)
			if !strings.Contains(cmd, tc.wantDiscovery) || !strings.Contains(cmd, tc.wantRelation) {
				t.Fatalf("%s: recovery command = %q, want discovery %q and relation %q", tc.name, cmd, tc.wantDiscovery, tc.wantRelation)
			}
		})
	}
}

func TestRecordsRecoveryOffersNoFilterWithoutAKnownRelation(t *testing.T) {
	f, ctx, frame, observed := recordsRecoveryFixture(t)
	alpha := recordsEntry(t, frame, "alpha")

	t.Run("unknown failed database offers no command", func(t *testing.T) {
		var missingEntry workspace.Entry
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
			Host:     tools.InvocationHost{Databases: frame},
		}
		if _, ok := projectpaths.DatabaseRecovery(tc, f.Boundary, &missingEntry, "source_diff")(t.Context(), f.Session, "fixture"); ok {
			t.Fatal("expected DatabaseRecovery to return ok=false (no command) when failed database entry is unknown")
		}
	})

	t.Run("recoveryEntryForError falls back to opened entry for plain error", func(t *testing.T) {
		if target, known := recoveryEntryForError(frame, &alpha, errors.New("plain error")); !known || target != &alpha {
			t.Fatalf("recoveryEntryForError(plain error) = (%+v, %v), want (&alpha, true)", target, known)
		}
	})

	t.Run("refusal during prepare on unknown relation offers no filter recovery", func(t *testing.T) {
		*observed = nil
		raw, err := f.Call(t, ctx, `sqlite3 -readonly "$db/`+alpha.Name+`" "SELECT * FROM unknown_relation_for_prepare_refusal"`)
		testutil.FailErr(t, "prepare refusal call", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "prepare refusal decode", json.Unmarshal([]byte(raw), &out))
		if out.Status == 0 {
			t.Fatalf("expected non-zero status on unknown relation prepare refusal, got %+v", out)
		}
		if len(*observed) != 0 {
			t.Fatalf("unknown relation prepare refusal should not offer filter recovery, got %+v", *observed)
		}
	})
}

// recordsRecoveryFixture lets a program read the records of two folders and
// collects the next steps offered when a query lacks a required filter.
func recordsRecoveryFixture(t *testing.T) (*programtest.Fixture, context.Context, *workspace.Frame, *[]oar.ResolvedSteps) {
	t.Helper()
	f, _, frame, _ := recordsFixture(t, []string{"alpha", "beta"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	programs := promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})
	ctx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command").WithProgramTable(programs))
	wireRecordsRecovery(t, f)
	observed := &[]oar.ResolvedSteps{}
	obsKey := t.Name() + "/filter"
	oar.ActiveNextStepObservers.Store(obsKey, oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if r.ID == policycode.CommandRecordsFilterRequired.String() {
			*observed = append(*observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(obsKey) })
	return f, ctx, frame, observed
}

func recordsEntry(t *testing.T, frame *workspace.Frame, label string) workspace.Entry {
	t.Helper()
	for _, entry := range frame.Entries() {
		if entry.Label == label && entry.Name != "" {
			return entry
		}
	}
	t.Fatalf("missing %s entry in frame: %+v", label, frame.Entries())
	return workspace.Entry{}
}

// recordWriteFixture runs commands that may write session records.
func recordWriteFixture(t *testing.T) (*programtest.Fixture, *recordcommitstest.Bench) {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:                    "fixture",
			Tools:                 map[string]bool{"command": true},
			CommandEffects:        toolcontract.AllCommandEffects(),
			Records:               []recordrelations.Kind{"session", "root", "coordination", "sandbox"},
			RecordWriteOperations: recordcommitstest.Operations(),
		}}
	})
	bench := recordcommitstest.New(t, f.Session)
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RecordReaders = bench.Readers()
	}
	f.Runtime.Executor.Records.SetWrites(toolexecution.RecordWrites{
		Store: bench.Store, Relations: recordcommitstest.Relations(), Profiles: f.Boundary,
		Rules:   recordcommitstest.NoRules,
		Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) { return tc, nil },
	})
	return f, bench
}

func insertResource(name string) string {
	return `sqlite3 "$db/` + workspace.RecordsName + `" "INSERT INTO host_resources(name) VALUES ('` + name + `')"`
}

// End-of-call requests wait for the whole command, through every sqlite3 in it
// and a later failure, and then run once.
func TestCommandSettlesEndOfCallRequestsAfterItsLastProgram(t *testing.T) {
	f, bench := recordWriteFixture(t)
	got := callComposedProgram(t, f, insertResource("one")+" && "+insertResource("two")+" && false")
	if got.Status == 0 {
		t.Fatalf("the trailing false succeeded: %+v", got)
	}
	if applied := bench.Effects(recordcommitstest.Resources, ""); !slices.Equal(applied, []string{"one", "two"}) || len(bench.Unsettled()) != 0 {
		t.Fatalf("applied %v, unsettled %v: %+v", applied, bench.Unsettled(), got)
	}
}

// A failure at the end of the command reaches its result, and recovery applies
// the requests once.
func TestCommandReportsUnsettledEndOfCallRequests(t *testing.T) {
	f, bench := recordWriteFixture(t)
	// The commit is the first durable step and the end of the call the second.
	bench.Faults.Arm(2, recordcommitstest.FailBefore)
	out, err := f.Call(t, t.Context(), insertResource("late"))
	var stop *toolrejection.ToolReject
	if !errors.As(err, &stop) || stop.Code != policycode.CommandDatabaseStateUnverified {
		t.Fatalf("command result %v: %v", err, out)
	}
	if applied := bench.Effects(recordcommitstest.Resources, ""); len(applied) != 0 || !slices.Equal(bench.Unsettled(), []string{"committed:"}) {
		t.Fatalf("applied %v, unsettled %v", applied, bench.Unsettled())
	}
	bench.Open()
	for range 2 {
		testutil.FailErr(t, "recover", bench.Store.RecoverAll(t.Context()))
	}
	if applied := bench.Effects(recordcommitstest.Resources, ""); !slices.Equal(applied, []string{"late"}) {
		t.Fatalf("applied %v", applied)
	}
}
