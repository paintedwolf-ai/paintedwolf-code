package toolhost

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testsetup/relationships"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	skilltools "github.com/lycaon/lycaon/internal/tools/native/skills"
)

// Obtain the executable blocks from the skills_read activation supplied by
// the stock resolver. Never execute a second copy of the authored queries.
func callerBlocks(t *testing.T, reader prompts.Reader) map[string][]string {
	t.Helper()
	roster, diags := extpacks.LoadEffectiveSkills(relationships.Stage(t, relationships.Trace))
	if len(diags) != 0 {
		t.Fatalf("unexpected study catalog errors: %v", diags)
	}
	vars, err := prompts.SkillVars(reader)
	testutil.FailErr(t, "skill profile", err)
	tool := skilltools.SkillsReadTool{
		Skills:       func(context.Context, tools.ToolContext) []skills.Skill { return roster },
		TemplateVars: func(context.Context, tools.ToolContext) map[string]any { return vars },
	}
	output := &tools.ToolInvocationOut{}
	_, err = tool.Run(t.Context(), map[string]any{"need": relationships.Trace, "resource": relationships.Reference}, tools.ToolContext{Effects: tools.InvocationEffects{Out: output}})
	testutil.FailErr(t, "activate caller resource", err)
	if output.Skill == nil {
		t.Fatal("missing activation")
	}
	blocks := databaseBlocks(t, output.Skill.Instructions)
	if len(blocks["sql"]) != 2 {
		t.Fatalf("expected two progressive queries, got %d", len(blocks["sql"]))
	}
	return blocks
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

func callerRows(t *testing.T, output string) {
	t.Helper()
	rows := strings.Split(strings.TrimSpace(output), "\n")
	if len(rows) != 2 {
		t.Fatalf("expected one declaration and one call, got %q", output)
	}
	def, call := strings.Split(rows[0], "|"), strings.Split(rows[1], "|")
	if len(def) != 4 || def[0] == "" || strings.Join(def[1:], "|") != "Callee|source.go|3" || len(call) != 9 ||
		strings.Join(call[:4], "|") != "Caller|source.go|2|16" || call[4] == "" || call[4] == def[0] ||
		call[5] != "0" || call[6] != "discarded" || call[7] == "" || call[7] == def[0] || call[7] == call[4] || call[8] != def[0] {
		t.Fatalf("wrong declaration identity, caller site or result use: %q", output)
	}
}

func verifyCallerCLI(t *testing.T, f *programtest.Fixture, reader prompts.Reader, operand string) {
	t.Helper()
	blocks := callerBlocks(t, reader)
	if len(blocks["sqlite"]) != 1 {
		t.Fatal("missing named binding")
	}
	script := blocks["sql"][0] + blocks["sqlite"][0] + blocks["sql"][1]
	out := callComposedProgram(t, f, "sqlite3 "+operand+" '"+strings.ReplaceAll(script, "'", "'\\''")+"'")
	if out.Status != 0 || out.CompletedEffects != 0 {
		t.Fatalf("caller reference CLI: %+v", out)
	}
	callerRows(t, out.Stdout)
}

func verifyCallerGuest(t *testing.T, reader prompts.Reader, header string, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	blocks := callerBlocks(t, reader)
	if len(blocks["python"]) != 1 {
		t.Fatal("missing guest binding")
	}
	code := fmt.Sprintf("%s\n    for row in db.execute(%q):\n        print(*row,sep='|')\n    sql=%q\n    %s\n", header, blocks["sql"][0], blocks["sql"][1], strings.ReplaceAll(strings.TrimSpace(blocks["python"][0]), "\n", "\n    "))
	out := run(map[string]any{"code": code})
	if out.Workspace.Rows != 2 || out.Workspace.Refused != 0 {
		t.Fatalf("guest workspace evidence: %+v", out.Workspace)
	}
	callerRows(t, out.Stdout)
}

// Use the same collision and encoding decisions in the rendered help,
// Bash expansion and guest. The root variable belongs to a real folder.
func verifyPythonCollision(t *testing.T, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse, ordinary string) {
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
	header := databasePythonHeader(t, managed)
	result := run(map[string]any{"code": header + "\n    for row in db.execute('" + query + "'):\n        print(*row, sep='|')\n"})
	if result.Stdout != cli.Stdout || result.Workspace.Rows != 1 || result.Workspace.Refused != 0 {
		t.Fatalf("colliding guest %+v", result)
	}
	reg.Roots[0].Visible = false
	if help() != ordinary {
		t.Fatal("withdrawn entry still offered in targeted help")
	}
}
