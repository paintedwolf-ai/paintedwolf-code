package database

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// callerLesson reads the caller query and its example symbol out of the
// shipped Python help. Never execute a second copy of the authored query.
func callerLesson(t *testing.T, help string) (program, query, symbol string) {
	t.Helper()
	blocks := databaseBlocks(t, help)["python"]
	if len(blocks) != 1 {
		t.Fatalf("expected one caller program, got %d", len(blocks))
	}
	_, call, ok := strings.Cut(blocks[0], "db.execute(")
	if !ok {
		t.Fatal("shipped help runs no query")
	}
	quotedQuery, err := strconv.QuotedPrefix(call)
	testutil.FailErr(t, "caller query", err)
	args, ok := strings.CutPrefix(call[len(quotedQuery):], ", (")
	if !ok {
		t.Fatal("caller query binds no symbol")
	}
	quotedSymbol, err := strconv.QuotedPrefix(args)
	testutil.FailErr(t, "caller symbol", err)
	query, err = strconv.Unquote(quotedQuery)
	testutil.FailErr(t, "decode caller query", err)
	symbol, err = strconv.Unquote(quotedSymbol)
	testutil.FailErr(t, "decode caller symbol", err)
	if strings.Count(query, "?") != 1 {
		t.Fatalf("expected one bound symbol in %q", query)
	}
	return blocks[0], query, symbol
}

func databasePythonHeader(t *testing.T, text string) string {
	t.Helper()
	blocks := databaseBlocks(t, text)["python"]
	if len(blocks) == 0 {
		return ""
	}
	header, _, ok := strings.Cut(blocks[0], "\n    ")
	if !ok || len(blocks) != 1 {
		t.Fatal("expected one executable Python connection")
	}
	return header
}

func databaseBlocks(t *testing.T, text string) map[string][]string {
	t.Helper()
	blocks := map[string][]string{}
	for i, body := range strings.Split(text, "```") {
		if i%2 == 0 {
			continue
		}
		lang, code, ok := strings.Cut(body, "\n")
		if !ok || strings.TrimSpace(code) == "" {
			t.Fatal("empty code block")
		}
		blocks[lang] = append(blocks[lang], code)
	}
	return blocks
}

// The fixture source calls Callee once, on line 2 of source.go.
const calledSymbol = "Callee"

func verifyCallerCLI(t *testing.T, f *databaseFixture, engine *prompts.FileTemplateEngine, operand string) {
	t.Helper()
	help, err := prompts.NewGuidanceRenderer(engine).RenderWithReach(t.Context(), promptstest.StockToolReach(t, "command"), "enrich/workspace-python", prompts.WorkspacePythonFacts("db", "root.db"))
	testutil.FailErr(t, "render shipped help", err)
	_, query, _ := callerLesson(t, help)
	script := ".parameter set :symbol '" + calledSymbol + "'\n" + strings.Replace(query, "?", ":symbol", 1) + ";\n"
	out := callComposedProgram(t, f, "sqlite3 "+operand+" '"+strings.ReplaceAll(script, "'", "'\\''")+"'")
	if out.Status != 0 || out.CompletedEffects != 0 || out.Stdout != "source.go|2\n" {
		t.Fatalf("shipped caller query in sqlite3: %+v", out)
	}
}

func verifyCallerGuest(t *testing.T, help string, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	program, _, symbol := callerLesson(t, help)
	out := run(map[string]any{"code": strings.ReplaceAll(program, strconv.Quote(symbol), strconv.Quote(calledSymbol))})
	if out.Stdout != "source.go 2\n" || out.Workspace.Rows != 1 || out.Workspace.Partial != 0 || out.Workspace.Refused != 0 {
		t.Fatalf("shipped caller program in Python: %+v", out)
	}
}

// Use the same collision and encoding decisions in the rendered help,
// Bash expansion and guest. The root variable belongs to a real folder.
func verifyPythonCollision(t *testing.T, f *databaseFixture, run func(map[string]any) portablepython.ToolResponse, ordinary string) {
	t.Helper()
	const label = "$x %名"
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "fixture"}, Roots: []workspace.Root{
		{ID: "root", Label: label, Variable: "db", Authority: "visible", ReadOnly: true, Visible: true},
	}}}
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "databases", "session"), nil)
	defer dir.Close()
	frame, err := dir.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "collision frame", err)
	shell, basename, ro := frame.Operand("root", label)
	if !ro || frame.Namespace() != "db_2" || basename != "$x %25%E5%90%8D.db" {
		t.Fatalf("collision not exercised: %s %s", frame.Namespace(), basename)
	}
	previous := f.Configure
	defer func() { f.Configure = previous }()
	f.Configure = func(tc *tools.ToolContext) {
		previous(tc)
		tc.Host.Databases = frame
		tc.Source.Roots = slices.Clone(tc.Source.Roots)
		for i, r := range tc.Source.Roots {
			if r.ID == "root" {
				tc.Source.Roots[i].Label = label
				tc.Source.Roots[i].Variable = "db"
			}
		}
	}
	const query = "SELECT path,callee FROM calls"
	cli := callComposedProgram(t, f, "sqlite3 "+shell+" '"+query+"'")
	if cli.Status != 0 || cli.CompletedEffects != 0 || cli.Stdout != "source.go|Callee\n" {
		t.Fatalf("colliding CLI %+v", cli)
	}
	help := func() string {
		return run(map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}}).Stdout
	}
	managed, ok := strings.CutPrefix(help(), ordinary+"\n")
	if !ok {
		t.Fatal("collision lost targeted help")
	}
	header := programtest.PythonHeader(t, managed)
	result := run(map[string]any{"code": header + "\n    for row in db.execute('" + query + "'):\n        print(*row, sep='|')\n"})
	if result.Stdout != cli.Stdout || result.Workspace.Rows != 1 || result.Workspace.Refused != 0 {
		t.Fatalf("colliding guest %+v", result)
	}
	reg.Roots[0].Visible = false
	if help() != ordinary {
		t.Fatal("withdrawn entry still offered in targeted help")
	}
}
