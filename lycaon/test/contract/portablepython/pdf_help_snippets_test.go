package portablepython

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func extractSinglePythonSnippet(t *testing.T, helpOutput, query string) string {
	t.Helper()
	const fenceStart = "```python\n"
	start := strings.Index(helpOutput, fenceStart)
	if start < 0 {
		t.Fatalf("help(%q) did not contain a ```python block:\n%s", query, helpOutput)
	}
	rest := helpOutput[start+len(fenceStart):]
	end := strings.Index(rest, "\n```")
	if end < 0 {
		t.Fatalf("help(%q) python fence was not closed:\n%s", query, helpOutput)
	}
	if strings.Contains(rest[end+4:], fenceStart) {
		t.Fatalf("help(%q) returned multiple python snippets, want focused single snippet:\n%s", query, helpOutput)
	}
	return rest[:end]
}

func runTargetedHelpQuery(t *testing.T, svc *portablepython.Service, wsDir, execID, query string) string {
	t.Helper()
	roots := []pythondocuments.HostRootConfig{{ID: "ws", Dir: wsDir}}
	resp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
		ExecutionID: execID,
		Caller: portablepython.Caller{
			CallID:    execID + "-call",
			SessionID: "pdf01-help-snippets",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "implement_investigate",
		},
		RawArgs:      map[string]any{"module": "portablepython.help", "args": []string{query}},
		Roots:        roots,
		MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
	})
	contractcheck.FailErr(t, "portablepython.help "+query, err)
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("portablepython.help %q failed: exit=%d stdout=%q stderr=%q", query, resp.ExitCode, resp.Stdout, resp.Stderr)
	}
	return resp.Stdout
}

func TestPDF01TargetedHelpSnippetsExecuteAgainstFixtures(t *testing.T) {
	svc := newPY10Service(t, t.TempDir())

	t.Run("inspect_pdf_links_snippet_is_read_only_and_extracts_uris", func(t *testing.T) {
		ws := t.TempDir()
		helpOut := runTargetedHelpQuery(t, svc, ws, "help-inspect", "inspect PDF links")
		snippet := extractSinglePythonSnippet(t, helpOut, "inspect PDF links")

		// Build a two-page report.pdf fixture with distinct text and clickable URI annotations.
		runPY10Code(t, svc, ws, "fixture-report", `
from fpdf import FPDF
pdf = FPDF()
pdf.add_font('DejaVu', '', '/packages/fonts/DejaVuSans.ttf')
pdf.add_page()
pdf.set_font('DejaVu', '', 12)
pdf.cell(0, 10, 'Page 1 Claim Alpha', link='https://example.com/claim-1', new_x='LMARGIN', new_y='NEXT')
pdf.add_page()
pdf.cell(0, 10, 'Page 2 Claim Beta', link='https://example.com/claim-2', new_x='LMARGIN', new_y='NEXT')
pdf.output('report.pdf')
`)

		snapshotDir := func(dir string) map[string][]byte {
			t.Helper()
			out := make(map[string][]byte)
			err := filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				rel, err := filepath.Rel(dir, p)
				if err != nil {
					return err
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				out[filepath.ToSlash(rel)] = b
				return nil
			})
			contractcheck.FailErr(t, "snapshot workspace", err)
			return out
		}
		beforeFiles := snapshotDir(ws)

		// Execute the exact returned snippet verbatim and assert its bound variables.
		checkScript := snippet + "\n" + `
assert page_count == 2, f"page_count={page_count}"
assert "Page 1 Claim Alpha" in texts[0], texts
assert "Page 2 Claim Beta" in texts[1], texts
assert links == [(1, "https://example.com/claim-1"), (2, "https://example.com/claim-2")], links
print("INSPECT_OK", page_count, len(links))
`
		resp := runPY10Code(t, svc, ws, "run-inspect-snippet", checkScript)
		if !strings.Contains(resp.Stdout, "INSPECT_OK 2 2") {
			t.Fatalf("unexpected inspect output: %q", resp.Stdout)
		}

		afterFiles := snapshotDir(ws)
		if len(afterFiles) != len(beforeFiles) {
			t.Fatalf("read-only inspect snippet mutated workspace file count: before=%d after=%d", len(beforeFiles), len(afterFiles))
		}
		for name, wantBytes := range beforeFiles {
			gotBytes, ok := afterFiles[name]
			if !ok {
				t.Fatalf("read-only inspect snippet removed file %q", name)
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("read-only inspect snippet mutated contents of %q", name)
			}
		}
	})

	t.Run("merge_pdf_snippet_preserves_page_order", func(t *testing.T) {
		ws := t.TempDir()
		helpOut := runTargetedHelpQuery(t, svc, ws, "help-merge", "merge PDF")
		snippet := extractSinglePythonSnippet(t, helpOut, "merge PDF")

		// Build part1.pdf and part2.pdf fixtures.
		runPY10Code(t, svc, ws, "fixture-parts", `
from fpdf import FPDF
for name, label in (('part1.pdf', 'Part One Alpha'), ('part2.pdf', 'Part Two Beta')):
    pdf = FPDF()
    pdf.add_font('DejaVu', '', '/packages/fonts/DejaVuSans.ttf')
    pdf.add_page()
    pdf.set_font('DejaVu', '', 12)
    pdf.cell(0, 10, label, new_x='LMARGIN', new_y='NEXT')
    pdf.output(name)
`)

		// Execute the exact returned merge snippet verbatim, then verify page order.
		checkScript := snippet + "\n" + `
from pypdf import PdfReader
merged = PdfReader('merged.pdf')
assert len(merged.pages) == 2, len(merged.pages)
p1 = merged.pages[0].extract_text() or ''
p2 = merged.pages[1].extract_text() or ''
assert 'Part One Alpha' in p1, p1
assert 'Part Two Beta' in p2, p2
print("MERGE_OK", len(merged.pages))
`
		resp := runPY10Code(t, svc, ws, "run-merge-snippet", checkScript)
		if !strings.Contains(resp.Stdout, "MERGE_OK 2") {
			t.Fatalf("unexpected merge output: %q", resp.Stdout)
		}
	})
}
