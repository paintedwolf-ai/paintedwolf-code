package inject_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func view() api.ViewContext {
	return api.ViewContext{Editors: []api.ViewEditor{}, Diffs: []api.ViewPath{}, Findings: []api.ViewFinding{}}
}

func render(t *testing.T, v api.ViewContext) string {
	t.Helper()
	return inject.RenderViewContextBlock(context.Background(), promptstest.InjectRenderer(t), "sess", v)
}

func lineWith(block, value string) string {
	for _, line := range strings.Split(block, "\n") {
		if strings.Contains(line, value) {
			return line
		}
	}
	return ""
}

// Each state's row carries the values the state supplies, and no other row borrows them.
func TestRenderViewContextBlockStatesEverySuppliedFact(t *testing.T) {
	cases := []struct {
		name string
		set  func(*api.ViewContext)
		key  string
		want []string
	}{
		{"editor", func(v *api.ViewContext) {
			v.Editors = []api.ViewEditor{{DisplayPath: "src/app.ts"}}
		}, "src/app.ts", nil},
		{"selection", func(v *api.ViewContext) {
			v.Editors = []api.ViewEditor{{DisplayPath: "@docs/guide.md", Selection: &api.ViewSelection{StartLine: 42, EndLine: 88}}}
		}, "@docs/guide.md", []string{"42", "88"}},
		{"one line", func(v *api.ViewContext) {
			v.Editors = []api.ViewEditor{{DisplayPath: "a.go", Selection: &api.ViewSelection{StartLine: 7, EndLine: 7}}}
		}, "a.go", []string{"7"}},
		{"cursor", func(v *api.ViewContext) {
			v.Editors = []api.ViewEditor{{DisplayPath: "b.go", Selection: &api.ViewSelection{StartLine: 13, EndLine: 13, Cursor: true}}}
		}, "b.go", []string{"13"}},
		{"diff", func(v *api.ViewContext) { v.Diffs = []api.ViewPath{{DisplayPath: "login.go"}} }, "login.go", nil},
		{"folder", func(v *api.ViewContext) { v.Folder = &api.ViewPath{DisplayPath: "@docs/api"} }, "@docs/api", nil},
		{"search", func(v *api.ViewContext) {
			v.Search = &api.ViewSearch{Query: `Legacy "Token"`, Hit: &api.ViewLocation{DisplayPath: "auth.go", Line: 31}}
		}, strconv.Quote(`Legacy "Token"`), []string{"auth.go:31"}},
		{"finding", func(v *api.ViewContext) {
			v.Findings = []api.ViewFinding{{RuleID: "go.sqli", Level: api.FindingLevelHigh, Location: &api.ViewLocation{DisplayPath: "db.go", Line: 9}}}
		}, "go.sqli", []string{string(api.FindingLevelHigh), "db.go:9"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := view()
			tc.set(&v)
			got := render(t, v)
			row := lineWith(got, tc.key)
			for _, want := range append([]string{tc.key}, tc.want...) {
				if !strings.Contains(row, want) {
					t.Fatalf("row %q lost the supplied value %q:\n%s", row, want, got)
				}
			}
		})
	}
}

func TestRenderViewContextBlockMarksUnsavedEditors(t *testing.T) {
	saved, unsaved := view(), view()
	saved.Editors = []api.ViewEditor{{DisplayPath: "a.go"}}
	unsaved.Editors = []api.ViewEditor{{DisplayPath: "a.go", Unsaved: true}}
	if lineWith(render(t, saved), "a.go") == lineWith(render(t, unsaved), "a.go") {
		t.Fatal("unsaved state did not change the editor row")
	}
}

func TestRenderViewContextBlockStatesAnEmptyView(t *testing.T) {
	shown := view()
	shown.Folder = &api.ViewPath{DisplayPath: "src"}
	empty, withFolder := render(t, view()), render(t, shown)
	if empty == "" || empty == withFolder || strings.Contains(empty, "src") {
		t.Fatalf("empty view block = %q", empty)
	}
}

func TestRenderViewContextBlockNeverNamesRetiredReadTool(t *testing.T) {
	editor := view()
	editor.Editors = []api.ViewEditor{{DisplayPath: "a.go", Unsaved: true}}
	got := render(t, editor)
	if strings.Contains(got, "`read`") {
		t.Fatalf("view-context leaked retired `read` tool: %q", got)
	}
	if !strings.Contains(got, "- Editor: a.go (unsaved)") {
		t.Fatalf("view-context lost editor fact: %q", got)
	}
}

// TestRenderViewContextBlockP1RenderMatrix verifies every row of the L1/P1
// render matrix in oar-and-prompts-contract.md.
func TestRenderViewContextBlockP1RenderMatrix(t *testing.T) {
	const header = "## In view\n\nWhat the person had in view when they sent the next message, most recently focused first within each kind:\n"

	cases := []struct {
		name string
		view api.ViewContext
		want string
	}{
		{
			name: "project editor only",
			view: api.ViewContext{
				Editors:  []api.ViewEditor{{DisplayPath: "src/config.ts"}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			},
			want: header + "- Editor: src/config.ts",
		},
		{
			name: "outside file editor",
			view: api.ViewContext{
				Editors:  []api.ViewEditor{{DisplayPath: "/outside/notes.md"}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			},
			want: header + "- Editor: /outside/notes.md",
		},
		{
			name: "worker file only",
			view: api.ViewContext{
				Editors:     []api.ViewEditor{},
				WorkerFiles: []api.ViewWorkerFile{{WorkspaceKey: "ws-a", WorkerName: "worker-a", DisplayPath: "src/config.ts"}},
				Diffs:       []api.ViewPath{},
				Findings:    []api.ViewFinding{},
			},
			want: header + "- Worker file: src/config.ts in worker worker-a's workspace, a read-only copy and not the project file",
		},
		{
			name: "worker file with cursor",
			view: api.ViewContext{
				Editors: []api.ViewEditor{},
				WorkerFiles: []api.ViewWorkerFile{{
					WorkspaceKey: "ws-a", WorkerName: "worker-a", DisplayPath: "src/config.ts",
					Selection: &api.ViewSelection{StartLine: 13, EndLine: 13, Cursor: true},
				}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			},
			want: header + "- Worker file: src/config.ts in worker worker-a's workspace, a read-only copy and not the project file, cursor on line 13",
		},
		{
			name: "worker file with single line selected",
			view: api.ViewContext{
				Editors: []api.ViewEditor{},
				WorkerFiles: []api.ViewWorkerFile{{
					WorkspaceKey: "ws-a", WorkerName: "worker-a", DisplayPath: "src/config.ts",
					Selection: &api.ViewSelection{StartLine: 7, EndLine: 7},
				}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			},
			want: header + "- Worker file: src/config.ts in worker worker-a's workspace, a read-only copy and not the project file, line 7 selected",
		},
		{
			name: "worker file with line range selected and multi-root @label path",
			view: api.ViewContext{
				Editors: []api.ViewEditor{},
				WorkerFiles: []api.ViewWorkerFile{{
					WorkspaceKey: "ws-a", WorkerName: "worker-a", DisplayPath: "@R2/src/config.ts",
					Selection: &api.ViewSelection{StartLine: 42, EndLine: 88},
				}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			},
			want: header + "- Worker file: @R2/src/config.ts in worker worker-a's workspace, a read-only copy and not the project file, lines 42-88 selected",
		},
		{
			name: "worker folder selected",
			view: api.ViewContext{
				Editors:  []api.ViewEditor{},
				Diffs:    []api.ViewPath{},
				Folder:   &api.ViewPath{DisplayPath: "src/api", WorkspaceKey: "ws-a", WorkerName: "worker-a"},
				Findings: []api.ViewFinding{},
			},
			want: header + "- File tree, folder last opened: src/api in worker worker-a's workspace",
		},
		{
			name: "project folder selected",
			view: api.ViewContext{
				Editors:  []api.ViewEditor{},
				Diffs:    []api.ViewPath{},
				Folder:   &api.ViewPath{DisplayPath: "src/api"},
				Findings: []api.ViewFinding{},
			},
			want: header + "- File tree, folder last opened: src/api",
		},
		{
			name: "project editor, two worker files, diff, and worker folder in L1 order",
			view: api.ViewContext{
				Editors: []api.ViewEditor{{DisplayPath: "src/config.ts"}},
				WorkerFiles: []api.ViewWorkerFile{
					{WorkspaceKey: "ws-b", WorkerName: "worker-b", DisplayPath: "src/b.ts"},
					{WorkspaceKey: "ws-a", WorkerName: "worker-a", DisplayPath: "@R2/src/a.ts"},
				},
				Diffs:    []api.ViewPath{{DisplayPath: "src/diff.ts"}},
				Folder:   &api.ViewPath{DisplayPath: "src", WorkspaceKey: "ws-a", WorkerName: "worker-a"},
				Findings: []api.ViewFinding{},
			},
			want: header +
				"- Editor: src/config.ts\n" +
				"- Worker file: src/b.ts in worker worker-b's workspace, a read-only copy and not the project file\n" +
				"- Worker file: @R2/src/a.ts in worker worker-a's workspace, a read-only copy and not the project file\n" +
				"- Diff: src/diff.ts\n" +
				"- File tree, folder last opened: src in worker worker-a's workspace",
		},
		{
			name: "redacted worker path via MapText",
			view: api.MapText(api.ViewContext{
				Editors: []api.ViewEditor{},
				WorkerFiles: []api.ViewWorkerFile{{
					WorkspaceKey: "ws-a",
					WorkerName:   "worker-a",
					Path:         "secrets/ghp_secret_value.txt",
					DisplayPath:  "secrets/ghp_secret_value.txt",
				}},
				Diffs:    []api.ViewPath{},
				Findings: []api.ViewFinding{},
			}, "", replaceTextScreen{old: "ghp_secret_value", new: "[REDACTED]"}),
			want: header + "- Worker file: secrets/[REDACTED].txt in worker worker-a's workspace, a read-only copy and not the project file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := render(t, tc.view)
			if got != tc.want {
				t.Fatalf("render mismatch\ngot:\n%s\n\nwant:\n%s", got, tc.want)
			}
		})
	}
}

type replaceTextScreen struct{ old, new string }

func (s replaceTextScreen) Text(_ api.TextField, value string) string {
	return strings.ReplaceAll(value, s.old, s.new)
}

func (replaceTextScreen) Whole(string, []string) bool { return false }
