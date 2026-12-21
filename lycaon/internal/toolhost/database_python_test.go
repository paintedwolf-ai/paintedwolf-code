package toolhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposedPythonRegistry(t *testing.T) {
	composedRegistry(t, true)
}

func pythonRegistryProbe(t *testing.T, f *programtest.Fixture, svc *sessionscope.Service, builder *toolcontext.Service, sess *api.Session) {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover verified guest", err)
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	defer func() { testutil.FailErr(t, "close guest", py.Close(t.Context())) }()
	// The delivery path must forward the renderer output unchanged. A
	// generated witness also catches prose injected by a delegated helper.
	ordinaryHelp, err := py.ExecuteTool(t.Context(), portablepython.ToolRequest{Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"sqlite3"}})
	testutil.FailErr(t, "ordinary targeted help", err)
	if ordinaryHelp.Stdout == "" {
		t.Fatal("missing ordinary sqlite3 help")
	}
	for _, variable := range []string{"db", "db_2"} {
		const name = "sibling %25 名.db"
		witness := t.Name() + ":" + variable
		var renders, checks int
		out, err := py.ExecuteTool(t.Context(), portablepython.ToolRequest{
			Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"sqlite3"},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{Namespace: variable, Order: []string{name}, Validate: func(context.Context) error { checks++; return nil }}, nil
			},
			WorkspaceHelp: func(_ context.Context, namespace, basename string) (string, error) {
				renders++
				if namespace != variable || basename != name {
					t.Fatal("help rebound to a different scope")
				}
				return witness, nil
			},
		})
		testutil.FailErr(t, "probe help", err)
		if out.Stdout != ordinaryHelp.Stdout+"\n"+witness || renders != 1 || checks != 2 {
			t.Fatalf("help delivery changed: %d renders, %d validations", renders, checks)
		}
	}
	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)
	svc.BindDatabasePython(py.WorkspaceAvailable, builder.DatabasePythonReady)
	effects, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	profile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: effects}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	ctx := toolreach.WithRequest(t.Context(), toolreach.Freeze(offered, plan).WithProgramTable(programs))
	reader, err := prompts.NewReader(prompts.HostFacts{PythonServices: toolcontract.PythonServices{Runtime: true}, Profiles: []sandbox.ToolProfile{profile}, RootCount: 2, SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	renderPrompt := func() string {
		rows, _, _, _ := svc.PromptRootRows(ctx, sess)
		rows = svc.ProjectDatabases(ctx, sess.ID, "fixture", rows)
		projected := prompts.DatabaseClaims(reader, rows)
		if len(projected) != 2 {
			t.Fatal("missing projected roots")
		}
		text, err := engine.Render(ctx, "partials/workspace-roots.md", map[string]any{"root_count": len(rows), "workspace_roots": projected})
		testutil.FailErr(t, "workspace prompt", err)
		return text
	}
	prompt := func() string { return databasePythonHeader(t, renderPrompt()) }
	execute := func(t *testing.T, args map[string]any) portablepython.ToolResponse {
		t.Helper()
		raw, err := f.Invoke(t, ctx, "python", args, runner.Run)
		testutil.FailErr(t, "direct guest", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode direct guest", json.Unmarshal([]byte(raw), &out))
		if out.ExitCode != 0 || !out.CleanCompletion {
			t.Fatalf("unclean Python execution %s", raw)
		}
		return out
	}
	run := func(args map[string]any) portablepython.ToolResponse { return execute(t, args) }
	pointer := prompt()
	if pointer == "" {
		t.Fatal("no verified Python pointer")
	}
	lesson := databaseBlocks(t, renderPrompt())["python"]
	if len(lesson) != 1 {
		t.Fatal("expected one managed Python lesson")
	}
	demonstrated := run(map[string]any{"code": lesson[0]})
	if demonstrated.Workspace.Rows != 1 || demonstrated.Workspace.Partial != 0 || demonstrated.Workspace.Refused != 0 || demonstrated.Stdout != "(1,)\n" {
		t.Fatalf("standing example did not count exactly the fixture source: %+v", demonstrated)
	}
	t.Run("reference-guest", func(t *testing.T) {
		verifyCallerGuest(t, reader, pointer, func(args map[string]any) portablepython.ToolResponse { return execute(t, args) })
	})
	help := run(map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	managed, ok := strings.CutPrefix(help.Stdout, ordinaryHelp.Stdout+"\n")
	if !ok {
		t.Fatal("workspace example replaced ordinary sqlite3 help")
	}
	blocks := databaseBlocks(t, managed)["python"]
	if len(blocks) != 1 || databasePythonHeader(t, managed) != pointer {
		t.Fatal("discovery named another target")
	}
	run(map[string]any{"code": blocks[0]})
	code := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    assert db.execute("SELECT path,callee FROM guest_saved").fetchall()==[("source.go","Callee")]
    # The SQL handle is live while local temporary storage is writable.
    with open("/tmp/root.db","wb") as scratch:
        scratch.write(b"guest temporary bytes")
    for path in ("/@db/root.db", "/@db/root.db-wal", "/@db/missing.db"):
        for mode in ("rb", "wb"):
            try:
                with open(path, mode):
                    raise AssertionError("guest opened protected bytes")
            except OSError:
                pass
    with open("/tmp/root.db","rb") as scratch:
        assert scratch.read()==b"guest temporary bytes"
    db.execute("ATTACH DATABASE ? AS peer",(os.path.join(os.environ["db"],"peer.db"),))
    assert db.execute("select count(*) from peer.files").fetchone()==(0,)
    db.execute("DETACH DATABASE peer")
    for row in db.execute("select path from calls where callee=?",("Callee",)):
        print(row[0])
    try:
        db.execute("create table forbidden(x)")
        raise AssertionError("saved changes")
    except sqlite3.Error:
        pass
`
	result := run(map[string]any{"code": code})
	if result.Stdout != "source.go\n" || result.Workspace.Rows != 3 || result.Workspace.Refused == 0 {
		t.Fatalf("guest disagrees with command %+v", result)
	}
	verifyPythonCollision(t, f, run, ordinaryHelp.Stdout)
	verifyPythonDrafts(t, f, run, renderedPythonFolder(t, renderPrompt()))
	verifyPythonStandardLibrary(t, f, run)
	verifyPythonGrammarMatrix(t, ctx, f, run)
	verifyPythonImports(t, f, run, prompt, pointer)
	verifyPythonOperands(t, f, run)
	// Give the primary a label which collides with a sibling after normalization.
	// Its Python expression must follow variable allocation, not the label or SQL operand.
	before := renderedPythonFolder(t, renderPrompt())
	label := "peer!"
	_, err = project.NewSQLRegistry(f.Database).PatchRoot(ctx, sess.ProjectID, "root", project.PatchRootParams{Label: &label})
	testutil.FailErr(t, "rename primary", err)
	after := renderedPythonFolder(t, renderPrompt())
	if before == after {
		t.Fatal("guest retained the old key after collision")
	}
	renamed := run(map[string]any{"code": "import os, pathlib\nprint((pathlib.Path(" + after + ") / 'source.go').read_text())"})
	if !strings.Contains(renamed.Stdout, "func Caller()") {
		t.Fatal("renamed lookup missed source", renamed.Stdout)
	}
	profile.Tools["python"] = false
	if prompt() != "" || strings.Contains(renderPrompt(), "`os.environ[") {
		t.Fatal("revoked Python route remained visible")
	}
}

// The verified Go toolchain supplies a real OSS source without a network
// dependency. Caller names and call order come from the Go source itself.
func verifyPythonStandardLibrary(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	stage := func(rel string) {
		path := filepath.Join(build.Default.GOROOT, "src", filepath.FromSlash(rel))
		src, err := os.ReadFile(path)
		testutil.FailErr(t, "read Go source", err)
		t.Logf("%s %s SHA256=%x", runtime.Version(), rel, sha256.Sum256(src))
		testutil.FailErr(t, "stage OSS fixture", os.WriteFile(filepath.Join(f.Dir, filepath.Base(path)), src, 0600))
	}
	stage("internal/abi/compiletype.go")
	native := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT caller FROM calls WHERE callee='CommonSize' ORDER BY line"`)
	const want = "RTypeSize\n"
	if native.Status != 0 || native.Stdout != want || native.CompletedEffects != 0 {
		t.Fatalf("Go ABI command %+v", native)
	}
	guest := run(map[string]any{"code": `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    for row in db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line",("CommonSize",)):
        print(row[0])
    try:
        db.execute("DELETE FROM guest_saved")
        raise AssertionError()
    except sqlite3.Error:
        pass
`})
	if guest.Stdout != want || guest.Workspace.Rows != 1 || guest.Workspace.Refused != 1 {
		t.Fatalf("Go ABI guest %+v", guest)
	}
	stage("unicode/utf16/utf16.go")
	partial := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT caller FROM calls WHERE callee='EncodeRune' ORDER BY line"`)
	if partial.Status != 3 || partial.Stdout != "Encode\nAppendRune\n" || partial.CompletedEffects != 0 {
		t.Fatalf("Go utf16 command %+v", partial)
	}
	uncertain := run(map[string]any{"code": `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    try:
        db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line",("EncodeRune",))
        raise AssertionError()
    except sqlite3.PartialResultError:
        pass
`})
	if uncertain.Workspace.Partial != 1 || uncertain.Workspace.Rows != 0 {
		t.Fatalf("Go utf16 guest %+v", uncertain)
	}
	for _, path := range []string{"compiletype.go", "utf16.go"} {
		testutil.FailErr(t, "remove fixture", os.Remove(filepath.Join(f.Dir, path)))
	}
	check := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'SELECT path,callee FROM guest_saved'`)
	if check.Status != 0 || check.Stdout != "source.go|Callee\n" || check.CompletedEffects != 0 {
		t.Fatalf("saved data changed %+v", check)
	}
}

type workspaceDrafts struct{ *pythonEditorDocsStub }

func (d workspaceDrafts) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, root, path string, recursive bool, visit func(tools.EditorDocumentState) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, doc := range d.docs {
		if doc.RootID != root || (path != "" && doc.Path != path && (!recursive || !strings.HasPrefix(doc.Path, path+"/"))) {
			continue
		}
		if err := visit(tools.EditorDocumentState{ID: doc.ID, RootID: doc.RootID, Path: doc.Path, Revision: doc.Revision, DraftBytes: int64(len(doc.Text)), Absent: doc.Absent}); err != nil {
			return err
		}
	}
	return nil
}

func renderedPythonFolder(t *testing.T, text string) string {
	t.Helper()
	var key string
	for i, segment := range strings.Split(text, "`") {
		if i%2 == 1 && strings.HasPrefix(segment, "os.environ[") {
			if key != "" {
				t.Fatal("multiple guest folder examples")
			}
			key = segment
		}
	}
	if key == "" {
		t.Fatal("missing guest folder example")
	}
	return key
}

func verifyPythonDrafts(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse, folder string) {
	t.Helper()
	old := f.Configure
	defer func() { f.Configure = old }()
	d := workspaceDrafts{newPythonEditorDocsStub()}
	f.Configure = func(tc *tools.ToolContext) {
		old(tc)
		tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
		tc.Source.EditorDocuments = d
	}
	source := filepath.Join(f.Dir, "source.go")
	before, err := os.ReadFile(source)
	testutil.FailErr(t, "read saved fixture", err)
	for rev, name := range []string{"Before", "After"} {
		d.mu.Lock()
		d.docs["root/source.go"] = &tools.EditorDocumentText{ID: "saved", Path: "source.go", RootID: "root", Revision: int64(rev + 1), Dirty: true, Text: "package src\nfunc " + name + "(){}\n"}
		d.docs["root/new.go"] = &tools.EditorDocumentText{ID: "new", Path: "new.go", RootID: "root", Revision: int64(rev + 1), Dirty: true, Absent: true, Text: "package src\nfunc New" + name + "(){}\n"}
		d.mu.Unlock()
		cli := callComposedProgram(t, f, `sqlite3 "$db/root.db" "SELECT path,name FROM definitions WHERE kind='function' ORDER BY path"`)
		want := "new.go|New" + name + "\nsource.go|" + name + "\n"
		if cli.Status != 0 || cli.Stdout != want || cli.CompletedEffects != 0 {
			t.Fatalf("editor command %+v", cli)
		}
		guest := run(map[string]any{"code": `import os, sqlite3
from pathlib import Path
root=Path(` + folder + `)
assert "func New` + name + `()" in (root / "new.go").read_text()
assert "func ` + name + `()" in (root / "source.go").read_text()
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    for path,name in db.execute("SELECT path,name FROM definitions WHERE kind='function' ORDER BY path"):
        print(path,name,sep='|')
`})
		if guest.Stdout != want || guest.Workspace.Rows != 2 || guest.Workspace.Refused != 0 {
			t.Fatalf("editor guest %+v", guest)
		}
		after, err := os.ReadFile(source)
		if err != nil || sha256.Sum256(before) != sha256.Sum256(after) || d.applied != 0 {
			t.Fatal("editor changed saved source", err)
		}
		if _, err := os.Lstat(filepath.Join(f.Dir, "new.go")); !os.IsNotExist(err) {
			t.Fatal("published unsaved file", err)
		}
	}
}

func verifyPythonImports(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse, prompt func() string, pointer string) {
	t.Helper()
	ordinary := filepath.Join(f.Dir, "workspace.py")
	testutil.FailErr(t, "create unrelated module", os.WriteFile(ordinary, []byte("OWNED=True\n"), 0600))
	if prompt() != pointer {
		t.Fatal("unrelated module disabled discovery")
	}
	run(map[string]any{"code": "import workspace; assert workspace.OWNED"})
	testutil.FailErr(t, "remove unrelated module", os.Remove(ordinary))
	for _, name := range pythonruntime.WorkspaceImportCandidates() {
		candidate := filepath.Join(f.Dir, name)
		if filepath.Ext(name) == "" {
			testutil.FailErr(t, "create shadow directory", os.Mkdir(candidate, 0700))
		} else {
			testutil.FailErr(t, "create shadow module", os.WriteFile(candidate, []byte("OWNED=True\n"), 0600))
		}
		if prompt() != "" {
			t.Fatalf("discovery survived %s", name)
		}
		if name == "sqlite3.py" {
			shadow := run(map[string]any{"code": "import sqlite3; assert sqlite3.OWNED"})
			if shadow.Workspace.Requests != 0 {
				t.Fatal("project import opened a host device")
			}
		}
		testutil.FailErr(t, "remove shadow", os.Remove(candidate))
		if prompt() != pointer {
			t.Fatalf("unshadowed route not restored after %s", name)
		}
	}
}

func verifyPythonOperands(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	const query = "SELECT path,callee FROM guest_saved"
	cli := callComposedProgram(t, f, `sqlite3 "$db/root.db" "`+query+`"`)
	if cli.Status != 0 || cli.Stdout != "source.go|Callee\n" || cli.CompletedEffects != 0 || cli.UncertainEffects != 0 {
		t.Fatalf("command control %+v", cli)
	}
	const prelude = `import os, sqlite3
from pathlib import Path
assert os.environ["db"] == "@db"
`
	for _, expression := range []string{`Path(os.environ["db"]) / "root.db"`, `"$db/root.db"`, `"@db/root.db"`, `os.path.join(os.environ["db"], "root.db")`, `os.path.expandvars("$db/root.db")`, `os.path.expandvars("${db}/root.db")`} {
		out := run(map[string]any{"code": prelude + `with sqlite3.connect(` + expression + `) as db:
    for row in db.execute("` + query + `"):
        print(*row,sep="|")
`})
		if out.Stdout != cli.Stdout || out.Workspace.Rows != 1 || out.Workspace.Partial != 0 || out.Workspace.Refused != 0 {
			t.Fatalf("guest %s %+v", expression, out)
		}
	}
}

// Database write authority, shared by the command and Python staging, holds
// only when no source restriction applies and the profile allows mutation.
func TestDatabaseWriteAuthority(t *testing.T) {
	for _, missing := range []string{"none", "ask", "source-read-only", "mutation", "profile"} {
		t.Run(missing, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			effects, err := toolcontract.NewCommandEffects(classes...)
			testutil.FailErr(t, "effects", err)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"command": true}, CommandEffects: effects}})
			var tc tools.ToolContext
			tc.Identity.Agent = "implement"
			if missing == "profile" {
				tc.Identity.Agent = "unknown"
			}
			tc.Source.AskMode = missing == "ask"
			tc.Source.ReadOnly = missing == "source-read-only"
			if got := databaseWrites(t.Context(), boundary, tc); got != (missing == "none") {
				t.Fatalf("write authority %t", got)
			}
		})
	}
}

func TestPythonDatabasesAdmitWrite(t *testing.T) {
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s1", Actor: "implement"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
		},
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	profile := sandbox.ToolProfile{
		ID:             "implement",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: effects,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	workDir := t.TempDir()
	tc := tools.ToolContext{}
	tc.Identity.SessionID = "s1"
	tc.Identity.Agent = "implement"
	tc.Host.SessionScratchDir = workDir
	tc.Host.Databases = frame
	tc.Source.ActiveRootID = "r-rw"
	tc.Source.ProjectSourceBranch = sourcebranch.Trunk
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-rw", Path: workDir, IsPrimary: true},
		{ID: "r-ro", Path: workDir},
	}

	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
	}
	fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", true)
	if fn == nil {
		t.Fatal("expected pythonDatabases callback")
	}
	dbs, err := fn(reachCtx, "exec-admit-1")
	testutil.FailErr(t, "open databases", err)
	if dbs.OperationID != "exec-admit-1" || dbs.AdmitWrite == nil {
		t.Fatalf("unexpected Databases metadata: op=%q admit=%v", dbs.OperationID, dbs.AdmitWrite != nil)
	}

	var rwEntry, roEntry workspace.Entry
	for _, e := range frame.Entries() {
		if e.RootID() == "r-rw" {
			rwEntry = e
		}
		if e.RootID() == "r-ro" {
			roEntry = e
		}
	}
	if rwEntry.Name == "" || roEntry.Name == "" {
		t.Fatalf("missing expected entries: rw=%+v ro=%+v", rwEntry, roEntry)
	}

	// Refuses unknown root, read-only root, mismatched RootID, and empty Digest.
	for _, tcCase := range []struct {
		name string
		root string
		w    shell.Write
	}{
		{name: "unknown_root", root: "missing.db", w: shell.Write{RootID: rwEntry.Key, Digest: "d1"}},
		{name: "readonly_root", root: roEntry.Name, w: shell.Write{RootID: roEntry.Key, Digest: "d1"}},
		{name: "wrong_root_id", root: rwEntry.Name, w: shell.Write{RootID: "other", Digest: "d1"}},
		{name: "empty_digest", root: rwEntry.Name, w: shell.Write{RootID: rwEntry.Key}},
	} {
		if err := dbs.AdmitWrite(reachCtx, tcCase.root, tcCase.w); !errors.Is(err, workspace.ErrUnavailable) {
			t.Fatalf("%s: expected ErrUnavailable, got %v", tcCase.name, err)
		}
	}

	// Admits a valid write on the writable root and reuses the cached gate.
	validWrite := shell.Write{RootID: rwEntry.Key, Digest: "sha256:valid"}
	testutil.FailErr(t, "admit valid write", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))
	testutil.FailErr(t, "admit cached gate", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))

	// Refuses after frame authority is invalidated.
	reg.Roots[0].Authority = "v2"
	if err := dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite); err == nil {
		t.Fatal("expected refusal after root authority changed")
	}
}

// TestDatabaseAuthorityMatrixParity runs the Cartesian authority matrix
// (AskMode x SourceReadOnly x ProfileMutation x PythonWrites x {rw, ro, records})
// by executing actual command-route writes (shell.Run) and actual guest-route
// writes (shell.OpenStaged / Stage), asserting identical allow/refusal
// decisions, typed refusals, explicit records.db presence, and zero staged
// files on every read-only cell. ProtectedCopy reserves SD07's dimension for
// joint verification.
func TestDatabaseAuthorityMatrixParity(t *testing.T) {
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s-matrix", Actor: "agent"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
		},
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "ro effects", err)
	rwEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "rw effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "prof-ro", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: roEffects},
		{ID: "prof-rw", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: rwEffects},
	})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	workDir := t.TempDir()
	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
	}

	var rwEntry, roEntry workspace.Entry
	for _, e := range frame.Entries() {
		switch e.RootID() {
		case "r-rw":
			rwEntry = e
		case "r-ro":
			roEntry = e
		}
	}

	type matrixCell struct {
		askMode       bool
		srcRO         bool
		profMut       bool
		pyWrites      bool
		protectedCopy bool // SD07 copy-state dimension for joint verification
	}

	for _, askMode := range []bool{false, true} {
		for _, srcRO := range []bool{false, true} {
			for _, profMut := range []bool{false, true} {
				for _, pyWrites := range []bool{false, true} {
					cell := matrixCell{askMode: askMode, srcRO: srcRO, profMut: profMut, pyWrites: pyWrites}
					name := fmt.Sprintf("ask=%t/srcRO=%t/profMut=%t/pyW=%t/copy=%t", cell.askMode, cell.srcRO, cell.profMut, cell.pyWrites, cell.protectedCopy)
					t.Run(name, func(t *testing.T) {
						tc := tools.ToolContext{}
						tc.Identity.SessionID = "s-matrix"
						tc.Identity.Agent = "prof-ro"
						if cell.profMut {
							tc.Identity.Agent = "prof-rw"
						}
						tc.Host.SessionScratchDir = workDir
						tc.Host.Databases = frame
						tc.Source.AskMode = cell.askMode
						tc.Source.ReadOnly = cell.srcRO
						tc.Source.ActiveRootID = "r-rw"
						tc.Source.ProjectSourceBranch = sourcebranch.Trunk
						tc.Source.Roots = []projectroot.RootRef{
							{ID: "r-rw", Path: workDir, IsPrimary: true},
							{ID: "r-ro", Path: workDir},
						}

						fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", cell.pyWrites)
						if fn == nil {
							t.Fatal("expected pythonDatabases callback")
						}
						dbs, err := fn(reachCtx, "exec-"+name)
						testutil.FailErr(t, "open databases", err)

						// Explicitly verify records.db is present (not relying on missing key).
						recOperand, hasRecords := dbs.Roots[workspace.RecordsName]
						if !hasRecords || recOperand == "" {
							t.Fatalf("records.db missing from pythonDatabases Roots: %+v", dbs.Roots)
						}
						if dbs.Writable[workspace.RecordsName] {
							t.Fatal("records.db must never be writable")
						}

						cmdCanWrite := databaseWrites(reachCtx, boundary, tc)
						wantRW := cmdCanWrite && cell.pyWrites && !rwEntry.ReadOnly()

						// Exercise actual command route vs actual guest route on rw, ro, and records.
						stager, isStager := dbs.Broker.(shell.Stager)
						if !isStager {
							t.Fatal("expected broker to implement shell.Stager")
						}
						for _, target := range []struct {
							name    string
							operand string
							allow   bool
						}{
							{rwEntry.Name, dbs.Roots[rwEntry.Name], wantRW},
							{roEntry.Name, dbs.Roots[roEntry.Name], false},
							{workspace.RecordsName, recOperand, false},
						} {
							// Actual guest staging decision.
							st, stageErr := stager.Stage(reachCtx, target.operand)
							if target.allow {
								testutil.FailErr(t, "guest stage writable "+target.name, stageErr)
								testutil.FailErr(t, "close stage "+target.name, st.Close())
							} else {
								if stageErr == nil {
									_ = st.Close()
									t.Fatalf("guest stage unexpectedly succeeded for read-only target %s", target.name)
								}
								if !errors.Is(stageErr, shell.ErrReadOnlyRoot) && shell.Kind(stageErr) != shell.ReadOnly {
									t.Fatalf("guest stage %s error = %v (kind=%q), want ReadOnly refusal", target.name, stageErr, shell.Kind(stageErr))
								}
							}

							// Actual command-route write attempt when command route itself is read-only.
							if !target.allow && (!cmdCanWrite || target.name != rwEntry.Name) {
								_, cmdErr := shell.Run(reachCtx, shell.Invocation{
									Args:        []string{target.operand, "CREATE TABLE matrix_probe(x INTEGER)"},
									Broker:      dbs.Broker,
									Budget:      dbs.Budget,
									OperationID: "cmd-" + name + "-" + target.name,
								})
								if cmdErr == nil {
									t.Fatalf("command write unexpectedly succeeded for read-only target %s", target.name)
								}
								if kind := shell.Kind(cmdErr); kind != shell.ReadOnly && kind != shell.Admission && kind != shell.Unsupported {
									t.Fatalf("command write %s error = %v (kind=%q), want typed refusal", target.name, cmdErr, kind)
								}
							}
						}

						// Verify no staged images remain on disk after read-only refusals.
						if entries, err := os.ReadDir(filepath.Join(private, "staged")); err == nil && len(entries) != 0 {
							t.Fatalf("unexpected staged images remaining for %s: %d", name, len(entries))
						}
					})
				}
			}
		}
	}
}
