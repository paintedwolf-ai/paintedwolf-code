package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/editorconfig"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func writeEditorConfig(t *testing.T, dir, body string) {
	t.Helper()
	testutil.FailErr(t, "write .editorconfig", os.WriteFile(filepath.Join(dir, ".editorconfig"), []byte(body), 0o644))
}

func mismatchDetails(t *testing.T, out *tools.ToolInvocationOut) map[string]any {
	t.Helper()
	if !out.Facts.HasCode(toolrejection.EditorConfigMismatchCode) {
		t.Fatalf("facts = %+v, want %s", out.Facts, toolrejection.EditorConfigMismatchCode)
	}
	if !out.Facts.Succeeded() {
		t.Fatalf("a mismatch must not change the write outcome: %+v", out.Facts)
	}
	return out.Facts.FeedbackFor(toolrejection.EditorConfigMismatchCode).Details
}

func TestWriteReportsDeclaredEditorConfigMismatchWithoutRewriting(t *testing.T) {
	dir := t.TempDir()
	writeEditorConfig(t, dir, "root = true\n[*.py]\nindent_style = space\nindent_size = 4\ntrim_trailing_whitespace = true\n")
	tctx := nativefixture.Context(dir)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	content := "def f():\n    x = 1\n\t\n    return x\n"
	_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Run(context.Background(), map[string]any{
		"path": "app.py", "content": content,
	}, tctx)
	testutil.FailErr(t, "write", err)

	raw, err := os.ReadFile(filepath.Join(dir, "app.py"))
	testutil.FailErr(t, "read written file", err)
	if string(raw) != content {
		t.Fatalf("the host rewrote agent text: %q", raw)
	}
	got := mismatchDetails(t, tctx.Effects.Out)
	want := map[string]any{
		"path":                     "app.py",
		"editorconfig_rules":       []string{"trim_trailing_whitespace", "indent_style"},
		"editorconfig_lines":       "app.py:3 trim_trailing_whitespace; app.py:3 indent_style",
		"editorconfig_paths":       []string{"app.py"},
		"editorconfig_files_total": 1,
		"editorconfig_entries": []string{
			"app.py:3 trim_trailing_whitespace",
			"app.py:3 indent_style",
		},
		"editorconfig_entries_total":    2,
		"editorconfig_entries_complete": true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("details = %#v, want %#v", got, want)
	}
}

func TestWriteReportsOnlyLinesItChanged(t *testing.T) {
	dir := t.TempDir()
	writeEditorConfig(t, dir, "[*]\ntrim_trailing_whitespace = true\n")
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old  \nkeep\n"), 0o644))
	edit := &WriteTool{Boundary: nativefixture.Boundary(t)}

	clean := nativefixture.Context(dir)
	clean.Effects.Out = &tools.ToolInvocationOut{}
	_, err := edit.Run(context.Background(), map[string]any{"path": "a.txt", "content": "old  \nkept\n"}, clean)
	testutil.FailErr(t, "clean edit", err)
	if clean.Effects.Out.Facts.HasCode(toolrejection.EditorConfigMismatchCode) {
		t.Fatalf("trailing whitespace the edit left alone was attributed to it: %+v", clean.Effects.Out.Facts)
	}

	dirty := nativefixture.Context(dir)
	dirty.Effects.Out = &tools.ToolInvocationOut{}
	_, err = edit.Run(context.Background(), map[string]any{"path": "a.txt", "content": "old  \nkept \n"}, dirty)
	testutil.FailErr(t, "dirty edit", err)
	if got := mismatchDetails(t, dirty.Effects.Out)["editorconfig_lines"]; got != "a.txt:2 trim_trailing_whitespace" {
		t.Fatalf("lines = %v", got)
	}
}

func TestWriteWithoutEditorConfigReportsNothing(t *testing.T) {
	dir := t.TempDir()
	tctx := nativefixture.Context(dir)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Run(context.Background(), map[string]any{
		"path": "notes.md", "content": "line with hard break  \n\t\n",
	}, tctx)
	testutil.FailErr(t, "write", err)
	if tctx.Effects.Out.Facts.HasCode(toolrejection.EditorConfigMismatchCode) {
		t.Fatalf("no rule is declared, so nothing may be reported: %+v", tctx.Effects.Out.Facts)
	}
}

// The open document serializes its own line endings, so the agent's LF text
// is not measured against end_of_line.
func TestOpenDocumentEditLeavesLineEndingsToTheDocument(t *testing.T) {
	dir := t.TempDir()
	writeEditorConfig(t, dir, "[*]\nend_of_line = crlf\ntrim_trailing_whitespace = true\n")
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package disk\n"), 0o644))
	docs := &fakeEditorDocuments{docs: map[string]*tools.EditorDocumentText{"r1/a.go": openDoc("doc-a", "package draft\n", true)}}
	tctx := editorCtx(dir, docs)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Run(context.Background(), map[string]any{
		"path": "a.go", "content": "package agent \n",
	}, tctx)
	testutil.FailErr(t, "edit", err)
	got := mismatchDetails(t, tctx.Effects.Out)
	if rules := got["editorconfig_rules"]; !reflect.DeepEqual(rules, []string{"trim_trailing_whitespace"}) {
		t.Fatalf("rules = %#v, want only trim_trailing_whitespace", rules)
	}
}

// Over delimiter-bearing, whitespace, control, and multibyte paths, multiple
// violations per file, and collection boundaries around MaxAdvisoryProducerListItems,
// reportEditorConfigMismatch preserves whole item boundaries, separates file
// totals from entry totals, and derives display text once from structured items.
func TestReportEditorConfigMismatchPreservesStructuredBoundariesAndCounts(t *testing.T) {
	t.Run("delimiter_whitespace_control_and_multibyte_multi_violation", func(t *testing.T) {
		tctx := tools.ToolContext{Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}}}
		paths := []string{
			"a, b; c.go",
			" lead; trail, .py ",
			"dir/\t\x1b[31m; ,.go",
			"src/日本語/a, b; c.go",
		}
		for i, p := range paths {
			viols := []editorconfig.Violation{
				{Rule: editorconfig.RuleTrimTrailingWhitespace, Lines: []int{i + 1}, LineCount: 1},
				{Rule: editorconfig.RuleIndentStyle, Lines: []int{i + 2}, LineCount: 1},
			}
			reportEditorConfigMismatch(tctx, editorConfigMismatch{path: p, violations: viols})
		}
		got := mismatchDetails(t, tctx.Effects.Out)
		if gotFiles, _ := got["editorconfig_files_total"].(int); gotFiles != len(paths) {
			t.Fatalf("editorconfig_files_total = %d, want %d", gotFiles, len(paths))
		}
		gotPaths, _ := got["editorconfig_paths"].([]string)
		if !reflect.DeepEqual(gotPaths, paths) {
			t.Fatalf("editorconfig_paths = %#v, want %#v", gotPaths, paths)
		}
		gotEntries, _ := got["editorconfig_entries"].([]string)
		wantEntries := make([]string, 0, len(paths)*2)
		for i, p := range paths {
			wantEntries = append(wantEntries,
				fmt.Sprintf("%s:%d trim_trailing_whitespace", p, i+1),
				fmt.Sprintf("%s:%d indent_style", p, i+2),
			)
		}
		if !reflect.DeepEqual(gotEntries, wantEntries) {
			t.Fatalf("editorconfig_entries = %#v, want %#v", gotEntries, wantEntries)
		}
		if gotTotal, _ := got["editorconfig_entries_total"].(int); gotTotal != len(wantEntries) {
			t.Fatalf("editorconfig_entries_total = %d, want %d", gotTotal, len(wantEntries))
		}
		if complete, _ := got["editorconfig_entries_complete"].(bool); !complete {
			t.Fatalf("editorconfig_entries_complete = %v, want true", got["editorconfig_entries_complete"])
		}
		if gotLines, _ := got["editorconfig_lines"].(string); gotLines != strings.Join(wantEntries, "; ") {
			t.Fatalf("editorconfig_lines did not match joined structured entries")
		}
	})

	t.Run("collection_boundaries_around_producer_cap", func(t *testing.T) {
		capN := guidance.MaxAdvisoryProducerListItems
		for _, files := range []int{capN/2 - 1, capN / 2, capN/2 + 1, capN + 2} {
			tctx := tools.ToolContext{Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}}}
			for i := range files {
				p := fmt.Sprintf("pkg/a, b; file_%03d.py", i)
				viols := []editorconfig.Violation{
					{Rule: editorconfig.RuleTrimTrailingWhitespace, Lines: []int{1}, LineCount: 1},
					{Rule: editorconfig.RuleIndentStyle, Lines: []int{2}, LineCount: 1},
				}
				reportEditorConfigMismatch(tctx, editorConfigMismatch{path: p, violations: viols})
			}
			got := mismatchDetails(t, tctx.Effects.Out)
			wantEntriesTotal := files * 2
			wantKept := min(wantEntriesTotal, capN)
			wantComplete := wantEntriesTotal <= capN
			gotEntries, _ := got["editorconfig_entries"].([]string)
			if len(gotEntries) != wantKept {
				t.Fatalf("files=%d: kept %d entries, want %d", files, len(gotEntries), wantKept)
			}
			if gotTotal, _ := got["editorconfig_entries_total"].(int); gotTotal != wantEntriesTotal {
				t.Fatalf("files=%d: entries_total = %d, want %d", files, gotTotal, wantEntriesTotal)
			}
			if gotFiles, _ := got["editorconfig_files_total"].(int); gotFiles != files {
				t.Fatalf("files=%d: files_total = %d, want %d", files, gotFiles, files)
			}
			if gotComplete, _ := got["editorconfig_entries_complete"].(bool); gotComplete != wantComplete {
				t.Fatalf("files=%d: complete = %v, want %v", files, gotComplete, wantComplete)
			}
			if gotLines, _ := got["editorconfig_lines"].(string); gotLines != strings.Join(gotEntries, "; ") {
				t.Fatalf("files=%d: editorconfig_lines diverged from kept structured entries", files)
			}
		}
	})
}
