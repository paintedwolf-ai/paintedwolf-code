package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/build"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposedPythonRegistry(t *testing.T) {
	composedRegistry(t, true)
}

// stagedGuest finds the packaged Python guest. Checkouts without one skip
// unless the run requires native packages.
func stagedGuest(t *testing.T) string {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
	return image
}

func pythonRegistryProbe(t *testing.T, f *databaseFixture, svc *sessionscope.Service, sess *api.Session) {
	t.Helper()
	image := stagedGuest(t)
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
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) portablepython.Databases {
				return portablepython.Databases{Namespace: variable, Order: []string{name}, Validate: func(context.Context, ...string) error { checks++; return nil }}
			},
				Help: func(_ context.Context, namespace, basename string, _ bool) (string, error) {
					renders++
					if namespace != variable || basename != name {
						t.Fatal("help rebound to a different scope")
					}
					return witness, nil
				}},
		})
		testutil.FailErr(t, "probe help", err)
		if out.Stdout != ordinaryHelp.Stdout+"\n"+witness || renders != 1 || checks != 2 {
			t.Fatalf("help delivery changed: %d renders, %d validations", renders, checks)
		}
	}
	f.Host.Commands.SetPortablePython(py)
	defer f.Host.Commands.SetPortablePython(nil)
	effects, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	profile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: effects}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.ResetProfile()
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	ctx := toolreach.WithRequest(t.Context(), toolreach.Freeze(offered, plan).WithProgramTable(programs))
	reader, err := prompts.NewReader(prompts.HostFacts{PythonServices: toolcontract.PythonServices{Runtime: true}, Profiles: []sandbox.ToolProfile{profile}, RootCount: 2, SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	renderPrompt := func() string {
		rows, _, _, _, err := svc.PromptRootRows(ctx, sess)
		testutil.FailErr(t, "PromptRootRows", err)
		rows = svc.ProjectDatabases(ctx, sess.ID, "fixture", rows)
		projected := prompts.DatabaseClaims(reader, rows)
		if len(projected) != 2 {
			t.Fatal("missing projected roots")
		}
		text, err := engine.Render(ctx, "partials/workspace-roots.md", map[string]any{"root_count": len(rows), "workspace_roots": projected})
		testutil.FailErr(t, "workspace prompt", err)
		return text
	}
	execute := func(t *testing.T, args map[string]any) portablepython.ToolResponse {
		t.Helper()
		raw, err := f.Invoke(t, ctx, "python", args)
		testutil.FailErr(t, "direct guest", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode direct guest", json.Unmarshal([]byte(raw), &out))
		if out.ExitCode != 0 || !out.CleanCompletion {
			t.Fatalf("unclean Python execution %s", raw)
		}
		return out
	}
	run := func(args map[string]any) portablepython.ToolResponse { return execute(t, args) }
	if blocks := programtest.CodeBlocks(t, renderPrompt())["python"]; len(blocks) != 0 {
		t.Fatal("standing prompt carries a Python lesson")
	}
	// Package help is the only surface that teaches the managed connection.
	// It names a target only while the project imports leave the route intact.
	managedHelp := func() string {
		help := run(map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
		managed, ok := strings.CutPrefix(help.Stdout, ordinaryHelp.Stdout)
		if !ok {
			t.Fatal("workspace example replaced ordinary sqlite3 help")
		}
		return managed
	}
	prompt := func() string { return programtest.PythonHeader(t, managedHelp()) }
	pointer := prompt()
	if pointer == "" {
		t.Fatal("no verified Python pointer")
	}
	t.Run("reference-guest", func(t *testing.T) {
		verifyCallerGuest(t, managedHelp(), func(args map[string]any) portablepython.ToolResponse { return execute(t, args) })
	})
	code := `import os, sqlite3, tempfile
from pathlib import Path
scratch_path = os.path.join(tempfile.gettempdir(), "root.db")
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    assert db.execute("SELECT path,callee FROM guest_saved").fetchall()==[("source.go","Callee")]
    # The SQL handle is live while local temporary storage is writable.
    with open(scratch_path,"wb") as scratch:
        scratch.write(b"guest temporary bytes")
    for path in ("/@db/root.db", "/@db/root.db-wal", "/@db/missing.db"):
        for mode in ("rb", "wb"):
            try:
                with open(path, mode):
                    raise AssertionError("guest opened protected bytes")
            except OSError:
                pass
    with open(scratch_path,"rb") as scratch:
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
	verifyPythonLimits(t, ctx, f)
	verifyPythonCollision(t, f, run, ordinaryHelp.Stdout)
	verifyPythonDrafts(t, f, run, renderedPythonFolder(t, renderPrompt()))
	verifyPythonStandardLibrary(t, f, run)
	verifyPythonGrammarMatrix(t, ctx, f, run)
	verifyPythonImports(t, f, run, prompt, pointer)
	verifyPythonOperands(t, f, run)
	verifyPythonAddresses(t, f, run)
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
	if strings.Contains(renderPrompt(), "`os.environ[") {
		t.Fatal("revoked Python route remained visible")
	}
}

// verifyPythonLimits runs a query without an end through the agent's own tool.
// The result names the limit that ended it, whether the program handles the
// error or not. The speed of the machine decides which limit comes first.
func verifyPythonLimits(t *testing.T, ctx context.Context, f *databaseFixture) {
	t.Helper()
	const query = `import sqlite3
with sqlite3.connect("$db/root.db") as db:
    db.execute("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n").fetchall()
`
	handled := "try:\n    " + strings.ReplaceAll(strings.TrimSpace(query), "\n", "\n    ") + "\nexcept sqlite3.DatabaseError as e:\n    print(e)\n"
	limits := []string{pythoncatalog.DatabaseLimit(15, 0), pythoncatalog.DatabaseLimit(0, 25_000_000)}
	for _, tc := range []struct {
		code   string
		exit   int
		answer func(portablepython.ToolResponse) string
	}{
		{query, 1, func(out portablepython.ToolResponse) string {
			_, message, _ := strings.Cut(out.Stderr, "QuotaExceededError: ")
			return message
		}},
		{handled, 0, func(out portablepython.ToolResponse) string { return out.Stdout }},
	} {
		raw, err := f.Invoke(t, ctx, "python", map[string]any{"code": tc.code})
		testutil.FailErr(t, "query without an end", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode the limited query", json.Unmarshal([]byte(raw), &out))
		if out.ExitCode != tc.exit || !slices.Contains(limits, strings.TrimSpace(tc.answer(out))) {
			t.Fatalf("the agent does not see which limit ended the query, exit %d: %s", out.ExitCode, raw)
		}
	}
}

// The verified Go toolchain supplies a real OSS source without a network
// dependency. Caller names and call order come from the Go source itself.
func verifyPythonStandardLibrary(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	goroot := build.Default.GOROOT
	if goroot == "" {
		out, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
		testutil.FailErr(t, "resolve GOROOT", err)
		goroot = strings.TrimSpace(string(out))
	}
	stage := func(rel string) {
		path := filepath.Join(goroot, "src", filepath.FromSlash(rel))
		src, err := os.ReadFile(path)
		testutil.FailErr(t, "read Go source", err)
		t.Logf("%s %s SHA256=%x", runtime.Version(), rel, sha256.Sum256(src))
		testutil.FailErr(t, "stage OSS fixture", os.WriteFile(filepath.Join(f.Dir, filepath.Base(path)), src, 0600))
		repochangetest.Touch(t, f.Dir)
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
	if partial.Status != 3 || partial.Stdout != "Encode\nAppendRune\n" || !strings.HasPrefix(partial.Stderr, "sqlite3: status=3 incomplete_evidence=true") || partial.CompletedEffects != 0 {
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

type workspaceDrafts struct {
	tools.EditorDocuments
	mu      sync.Mutex
	docs    map[string]*tools.EditorDocumentText
	applied int
}

// VisitAgentPublications offers nothing: these drafts are never published.
func (*workspaceDrafts) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

func newWorkspaceDrafts() *workspaceDrafts {
	return &workspaceDrafts{docs: make(map[string]*tools.EditorDocumentText)}
}

func (d *workspaceDrafts) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, ok := d.docs[rootID+"/"+path]
	if !ok {
		return tools.EditorDocumentText{}, false, nil
	}
	return *doc, true, nil
}

func (d *workspaceDrafts) DraftFile(_ context.Context, _, documentID string, revision int64) (tools.EditorDraftFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, doc := range d.docs {
		if doc.ID == documentID && (revision == 0 || revision == doc.Revision) {
			return tools.EditorDraftFile{Document: *doc, Content: doc.Text, Bytes: []byte(doc.Text)}, nil
		}
	}
	return tools.EditorDraftFile{}, tools.ErrEditorDocumentMoved
}

func (d *workspaceDrafts) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, root, path string, recursive bool, visit func(tools.EditorDocumentState) error) error {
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

func (d *workspaceDrafts) DocumentRevisions(context.Context, string) (map[string]int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	revisions := make(map[string]int64, len(d.docs))
	for _, doc := range d.docs {
		revisions[doc.ID] = doc.Revision
	}
	return revisions, nil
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

func verifyPythonDrafts(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse, folder string) {
	t.Helper()
	old := f.Configure
	defer func() { f.Configure = old }()
	d := newWorkspaceDrafts()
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
		d.docs["root/source.go"] = &tools.EditorDocumentText{ID: "saved", Path: "source.go", RootID: "root", Revision: int64(rev + 1), Text: "package src\nfunc " + name + "(){}\n"}
		d.docs["root/new.go"] = &tools.EditorDocumentText{ID: "new", Path: "new.go", RootID: "root", Revision: int64(rev + 1), Absent: true, Text: "package src\nfunc New" + name + "(){}\n"}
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

func verifyPythonImports(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse, prompt func() string, pointer string) {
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

// verifyPythonAddresses holds the command and the guest, which each decode an
// address in their own language, to one reading of the same addresses.
func verifyPythonAddresses(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	managed := map[string]bool{
		`@db/root.db`:                      true,
		`file:@db/root.db`:                 true,
		`file:%40db%2Froot.db?mode=ro`:     true,
		`file:///%40db/root.db`:            true,
		`file://localhost/@db/root.db#top`: true,
		`file:\@db\root.db`:                true,
		`file:@db%00/root.db`:              true,
		`file:%2540db/root.db`:             false,
		`file://LOCALHOST/@db/root.db`:     false,
		`file:other/@db/root.db`:           false,
		`file:@db_1/root.db`:               false,
		`@db_1/root.db`:                    false,
		`@db_02/root.db`:                   false,
		`@db_1234567890/root.db`:           false,
		`@dbase/root.db`:                   false,
	}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "fixture", ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session}}
	f.Configure(&tc)
	paths, err := projectpaths.NewProgramPaths(sandbox.WithSessionID(t.Context(), f.Session), f.Boundary, tc, ".")
	testutil.FailErr(t, "bind command paths", err)
	addresses := slices.Sorted(maps.Keys(managed))
	encoded, err := json.Marshal(addresses)
	testutil.FailErr(t, "encode addresses", err)
	out := run(map[string]any{"code": `import json, sqlite3
def managed(address):
    try:
        sqlite3.connect(address, uri=True, factory=lambda *args, **kwargs: None)
    except sqlite3.ProgrammingError:
        return True
    return False
print(json.dumps([managed(address) for address in json.loads(` + strconv.Quote(string(encoded)) + `)]))
`})
	var guest []bool
	testutil.FailErr(t, "decode guest reading", json.Unmarshal([]byte(out.Stdout), &guest))
	if len(guest) != len(addresses) {
		t.Fatalf("guest read %d of %d addresses", len(guest), len(addresses))
	}
	for i, address := range addresses {
		if host := projectpaths.DatabaseAddress(paths, address); host != managed[address] || guest[i] != managed[address] {
			t.Errorf("%s managed: command %v, guest %v, want %v", address, host, guest[i], managed[address])
		}
	}
}

func verifyPythonOperands(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse) {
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

// A single query visits every grammar through both installed routes. The
// independent marker set specifies exact byte offsets, not parser ordinals.
func verifyPythonGrammarMatrix(t *testing.T, ctx context.Context, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	for pass := range 2 {
		files := map[string]string{}
		for _, s := range grammar.Samples {
			path := s.Lang + "/" + s.Path
			src := s.Text
			if pass != 0 && s.Lang == "python" {
				src = "# π\n" + src
			}
			if pass == 0 || s.Lang == "python" {
				file := filepath.Join(f.Dir, filepath.FromSlash(path))
				testutil.FailErr(t, "create language directory", os.MkdirAll(filepath.Dir(file), 0700))
				testutil.FailErr(t, "seed grammar", os.WriteFile(file, []byte(src), 0600))
			}
			files[path] = src
		}
		repochangetest.Touch(t, f.Dir)
		sql, want := grammar.Containment(t, files, false)
		raw, err := f.Call(t, ctx, "sqlite3 \"$db/root.db\" \""+sql+"\"")
		testutil.FailErr(t, "native grammar query", err)
		var cli command.ProgramOutcome
		testutil.FailErr(t, "native grammar result", json.Unmarshal([]byte(raw), &cli))
		if cli.Status != 0 || cli.Stdout != want || cli.CompletedEffects != 0 {
			t.Fatalf("native grammar pass %d: %+v want %q", pass, cli, want)
		}
		code := fmt.Sprintf("import os, sqlite3\nfrom pathlib import Path\nwith sqlite3.connect(Path(os.environ[\"db\"]) / \"root.db\") as db:\n    for row in db.execute(%q):\n        print(*row,sep='|')\n", sql)
		guest := run(map[string]any{"code": code})
		if guest.Stdout != want || guest.Workspace.Rows != len(files) || guest.Workspace.Refused != 0 {
			t.Fatalf("direct Python grammar pass %d: %+v want %q", pass, guest, want)
		}
	}
}
