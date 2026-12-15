package toolhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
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
	for _, variable := range []string{"one", "sibling_2"} {
		witness := t.Name() + ":" + variable
		var renders, checks int
		out, err := py.ExecuteTool(t.Context(), portablepython.ToolRequest{
			Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"workspace"},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{Order: []string{variable}, Validate: func(context.Context) error { checks++; return nil }}, nil
			},
			WorkspaceHelp: func(_ context.Context, root string) (string, error) {
				renders++
				if root != variable {
					t.Fatal("help rebound to a different scope")
				}
				return witness, nil
			},
		})
		testutil.FailErr(t, "probe help", err)
		if out.Stdout != witness || renders != 1 || checks != 2 {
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
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 2, SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	prompt := func() string {
		rows, _, _, _ := svc.PromptRootRows(ctx, sess)
		rows = svc.ProjectDatabases(ctx, sess.ID, "fixture", rows)
		projected := prompts.DatabaseClaims(reader, rows)
		if len(projected) != 2 {
			t.Fatal("missing projected roots")
		}
		text, err := engine.Render(ctx, "partials/workspace-roots.md", map[string]any{"root_count": len(rows), "workspace_roots": projected})
		testutil.FailErr(t, "workspace prompt", err)
		for i, segment := range strings.Split(text, "`") {
			if i%2 == 1 && strings.Contains(segment, "workspace.connect(") {
				return segment
			}
		}
		return ""
	}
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
	t.Run("reference-guest", func(t *testing.T) {
		verifyCallerGuest(t, reader, func(args map[string]any) portablepython.ToolResponse { return execute(t, args) })
	})
	pointer := prompt()
	if pointer == "" {
		t.Fatal("no verified Python pointer")
	}
	help := run(map[string]any{"module": "portablepython.help", "args": []string{"workspace"}})
	if !strings.Contains(help.Stdout, pointer) {
		t.Fatal("discovery named another target")
	}
	start := strings.Index(help.Stdout, "import workspace")
	if start < 0 {
		t.Fatal("no executable guest example")
	}
	run(map[string]any{"code": help.Stdout[start:]})
	code := `import workspace
assert len(workspace.roots())==2
with workspace.connect(workspace.roots()[0]) as db:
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
    db.attach(workspace.roots()[1],"peer")
    assert db.execute("select count(*) from peer.files").fetchone()==(0,)
    for row in db.execute("select path from calls where callee=?",("Callee",)):
        print(row[0])
    try:
        db.execute("create table forbidden(x)")
        raise AssertionError("saved changes")
    except workspace.Error:
        pass
`
	result := run(map[string]any{"code": code})
	if result.Stdout != "source.go\n" || result.Workspace.Rows != 3 || result.Workspace.Refused == 0 {
		t.Fatalf("guest disagrees with command %+v", result)
	}
	verifyPythonDrafts(t, f, run)
	verifyPythonStandardLibrary(t, f, run)
	verifyPythonGrammarMatrix(t, ctx, f, run)
	candidate := filepath.Join(f.Dir, "workspace.py")
	testutil.FailErr(t, "create shadow", os.WriteFile(candidate, []byte("OWNED=True\n"), 0600))
	if prompt() != "" {
		t.Fatal("discovery survived shadow")
	}
	shadow := run(map[string]any{"code": "import workspace; assert workspace.OWNED"})
	if shadow.Workspace.Requests != 0 {
		t.Fatal("project import opened a host device")
	}
	testutil.FailErr(t, "remove shadow", os.Remove(candidate))
	if prompt() != pointer {
		t.Fatal("unshadowed route not restored")
	}
	profile.Tools["python"] = false
	if prompt() != "" {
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
	guest := run(map[string]any{"code": `import workspace
with workspace.connect(workspace.roots()[0]) as db:
    for row in db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line",("CommonSize",)):
        print(row[0])
    try:
        db.execute("DELETE FROM guest_saved")
        raise AssertionError()
    except workspace.Error:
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
	uncertain := run(map[string]any{"code": `import workspace
with workspace.connect(workspace.roots()[0]) as db:
    try:
        db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line",("EncodeRune",))
        raise AssertionError()
    except workspace.PartialResultError:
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

func verifyPythonDrafts(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse) {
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
		guest := run(map[string]any{"code": `import workspace
with workspace.connect(workspace.roots()[0]) as db:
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
