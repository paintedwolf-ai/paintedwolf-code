package portablepython

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func runPDF03Code(t *testing.T, svc *portablepython.Service, wsDir, execID, code string) *portablepython.ToolResponse {
	t.Helper()
	roots := []pythondocuments.HostRootConfig{{ID: "ws-pdf03", Dir: wsDir}}
	resp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
		ExecutionID: execID,
		Caller: portablepython.Caller{
			CallID:    execID + "-call",
			SessionID: "pdf03-reportlab-qual",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "implement_investigate",
		},
		RawArgs:      map[string]any{"code": code},
		Roots:        roots,
		MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
		Limits:       pythonruntime.ResourceLimits{Timeout: 120 * time.Second},
	})
	contractcheck.FailErr(t, "execute "+execID, err)
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("%s failed: exit=%d clean=%v stop=%+v stdout=%q stderr=%q",
			execID, resp.ExitCode, resp.CleanCompletion, resp.Stop, resp.Stdout, resp.Stderr)
	}
	if resp.Backend != pythonruntime.BackendNativeAOT {
		t.Fatalf("%s executed on backend=%q want %q", execID, resp.Backend, pythonruntime.BackendNativeAOT)
	}
	return resp
}

func TestPDF03_ReportLabAndPillow13ImageContract(t *testing.T) {
	svc := newNativeQualService(t, "")

	t.Run("discovery_and_inventory_routes", func(t *testing.T) {
		for _, tc := range []struct {
			query string
			wants []string
		}{
			{query: "reportlab", wants: []string{"reportlab 5.1.3", "Canvas", "Platypus", "repeatRows=1", "escape(", "/packages/fonts/DejaVuSans.ttf", "pypdf.PdfReader"}},
			{query: "Platypus", wants: []string{"reportlab", "SimpleDocTemplate", "repeatRows=1"}},
			{query: "generate PDF", wants: []string{"(fpdf2)", "(reportlab)"}},
			{query: "lay out a PDF report", wants: []string{"(fpdf2)", "(reportlab)"}},
		} {
			resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
				Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{tc.query},
			})
			contractcheck.FailErr(t, "portablepython.help "+tc.query, err)
			if !resp.CleanCompletion || resp.ExitCode != 0 {
				t.Fatalf("portablepython.help %q failed: exit=%d stderr=%q", tc.query, resp.ExitCode, resp.Stderr)
			}
			for _, want := range tc.wants {
				if !strings.Contains(resp.Stdout, want) {
					t.Errorf("portablepython.help(%q) missing %q:\n%s", tc.query, want, resp.Stdout)
				}
			}
		}

		pipResp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			Mode: pythonruntime.ModeModule, Module: "pip", Args: []string{"show", "reportlab", "Pillow"},
		})
		contractcheck.FailErr(t, "pip show reportlab Pillow", err)
		for _, want := range []string{"Name: reportlab\nVersion: 5.1.3", "Name: Pillow\nVersion: 13.0.0"} {
			if !strings.Contains(pipResp.Stdout, want) {
				t.Errorf("pip show missing %q:\n%s", want, pipResp.Stdout)
			}
		}
	})

	t.Run("linked_platypus_pagination_and_per_page_uri_annotations", func(t *testing.T) {
		ws := t.TempDir()
		resp := runPDF03Code(t, svc, ws, "pdf03-linked-platypus", `
from pathlib import Path
from xml.sax.saxutils import escape
from pypdf import PdfReader
from reportlab.lib import colors
from reportlab.lib.styles import ParagraphStyle
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.ttfonts import TTFont
from reportlab.platypus import SimpleDocTemplate, Table, TableStyle, Paragraph

font = "/packages/fonts/DejaVuSans.ttf"
pdfmetrics.registerFont(TTFont("DejaVu", font))
style = ParagraphStyle("Body", fontName="DejaVu", fontSize=10, leading=13)
prefix = "https://example.org/evidence/"
labels = [f"Row-{i:03}" for i in range(1, 73)]
rows = [["Finding", "Source"]]
for label in labels:
    title = escape(f"{label} — résumé & scope")
    rows.append([Paragraph(title, style), Paragraph(f'<a href="{prefix}{label}">{label}-cite</a>', style)])

out = Path("flow.pdf")
doc = SimpleDocTemplate(str(out), pagesize=(612, 792), leftMargin=36, rightMargin=36, topMargin=36, bottomMargin=36)
table = Table(rows, colWidths=[394, 134], repeatRows=1, rowHeights=24)
table.setStyle(TableStyle([("FONTNAME", (0, 0), (-1, -1), "DejaVu"), ("GRID", (0, 0), (-1, -1), 0.5, colors.black)]))
doc.build([table])

pages = PdfReader(out).pages
seen = []
for page in pages:
    content = page.extract_text()
    assert "Finding" in content and "Source" in content, f"missing repeated header: {content[:120]}"
    links = [ref.get_object() for ref in page["/Annots"]]
    urls = [link["/A"]["/URI"] for link in links if link["/Subtype"] == "/Link"]
    expected = [label for label in labels if f"{label}-cite" in content]
    assert urls == [prefix + label for label in expected], f"URL mismatch: {urls[:3]} vs {expected[:3]}"
    seen.extend(expected)
assert seen == labels and len(pages) == 3, f"expected 72 rows across 3 pages, got {len(seen)} across {len(pages)}"
print("PLATYPUS_LINKED_OK")
`)
		if !strings.Contains(resp.Stdout, "PLATYPUS_LINKED_OK") {
			t.Fatalf("unexpected stdout: %q", resp.Stdout)
		}
		if _, err := os.Stat(filepath.Join(ws, "flow.pdf")); err != nil {
			t.Fatalf("expected published flow.pdf: %v", err)
		}
	})

	t.Run("centered_rowspan_split_regression", func(t *testing.T) {
		ws := t.TempDir()
		resp := runPDF03Code(t, svc, ws, "pdf03-centered-rowspan", `
from reportlab.platypus import Table, TableStyle

table = Table(
    [["Central", "First"], ["", "Second"]],
    colWidths=[180, 180],
    rowHeights=16,
    splitInRow=1,
    style=TableStyle([
        ("SPAN", (0, 0), (0, 1)),
        ("VALIGN", (0, 0), (-1, -1), "MIDDLE"),
    ]),
)
table.wrap(400, 16)
parts = table.split(400, 16)
assert len(parts) == 2, f"expected 2 split fragments, got {len(parts)}"
print("ROWSPAN_SPLIT_OK")
`)
		if !strings.Contains(resp.Stdout, "ROWSPAN_SPLIT_OK") {
			t.Fatalf("unexpected stdout: %q", resp.Stdout)
		}
	})

	t.Run("on_demand_example_canvas_and_licenses", func(t *testing.T) {
		var rlSnippet string
		for _, ex := range pythoncatalog.OnDemandExamples() {
			if ex.ID == "reportlab" {
				rlSnippet = ex.Snippet
				break
			}
		}
		if rlSnippet == "" {
			t.Fatal("missing on-demand reportlab example in pythoncatalog")
		}

		ws := t.TempDir()
		code := `
import PIL
from PIL import Image as PILImage
from pathlib import Path
from pypdf import PdfReader
from reportlab.pdfgen import canvas as rl_canvas

assert PIL.__version__ == "13.0.0", f"unexpected Pillow version {PIL.__version__}"
PILImage.new("RGB", (180, 90), color=(32, 96, 160)).save("chart.png", format="PNG")
` + "\n" + rlSnippet + `

reader = PdfReader("report.pdf")
assert len(reader.pages) >= 1
text = reader.pages[0].extract_text()
assert "Quarterly Summary" in text and "Zurich & Tokyo" in text and "Q4 <final>" in text

c = rl_canvas.Canvas("canvas_marker.pdf", pagesize=(300, 200))
c.setFont("DejaVu", 12)
c.drawString(42, 120, "CANVAS_COORD_MARKER_42")
c.save()
c_text = PdfReader("canvas_marker.pdf").pages[0].extract_text()
assert "CANVAS_COORD_MARKER_42" in c_text

for rel in (
    "/packages/reportlab-5.1.3.dist-info/licenses/LICENSE",
    "/packages/reportlab/fonts/00readme.txt",
    "/packages/reportlab/fonts/bitstream-vera-license.txt",
    "/packages/reportlab/fonts/DarkGarden-copying.txt",
    "/packages/reportlab/fonts/DarkGarden-copying-gpl.txt",
    "/packages/reportlab/fonts/DarkGarden-readme.txt",
    "/packages/reportlab/fonts/DarkGarden.sfd",
):
    assert Path(rel).is_file(), f"missing preserved ReportLab license/font file: {rel}"

print("EXAMPLE_AND_LICENSES_OK")
`
		resp := runPDF03Code(t, svc, ws, "pdf03-example-and-licenses", code)
		if !strings.Contains(resp.Stdout, "EXAMPLE_AND_LICENSES_OK") {
			t.Fatalf("unexpected stdout: %q", resp.Stdout)
		}
	})

	t.Run("fail_closed_corrupted_package_data_and_wrong_engine_identity", func(t *testing.T) {
		imageDir, err := portablepython.DiscoverImageDir()
		contractcheck.FailErr(t, "discover staged image", err)
		engineDir, err := pythonruntime.DiscoverEngineDir(configlayout.EngineRoot())
		contractcheck.FailErr(t, "discover staged engine", err)

		copyStaged := func(t *testing.T) string {
			t.Helper()
			dst := filepath.Join(t.TempDir(), "engine-root")
			contractcheck.FailErr(t, "copy image", os.CopyFS(pythonruntime.StagedImageDir(dst), os.DirFS(imageDir)))
			contractcheck.FailErr(t, "copy engine", os.CopyFS(pythonruntime.StagedEngineDir(dst), os.DirFS(engineDir)))
			return dst
		}

		// 1. Corrupted ReportLab package data must fail closed on startup verification.
		corruptRoot := copyStaged(t)
		target := filepath.Join(pythonruntime.StagedImageDir(corruptRoot), "packages", "reportlab", "fonts", "00readme.txt")
		contractcheck.FailErr(t, "corrupt package data", os.WriteFile(target, []byte("corrupted-package-data"), 0o644))
		t.Setenv(configlayout.EnvEngineRoot, corruptRoot)
		t.Setenv(portablepython.EnvImageDir, "")
		t.Setenv(pythonruntime.EnvEngineDir, "")
		if badSvc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()}); err == nil {
			_ = badSvc.Close(t.Context())
			t.Fatal("expected fail-closed error for corrupted ReportLab package data")
		}

		// 2. Wrong engine identity (stale v0.5.0 cpython_wasm_sha256) must fail closed on startup verification.
		wrongEngineRoot := copyStaged(t)
		artManifest := filepath.Join(pythonruntime.StagedEngineDir(wrongEngineRoot), "artifact-manifest.json")
		raw, err := os.ReadFile(artManifest)
		contractcheck.FailErr(t, "read artifact-manifest.json", err)
		tampered := strings.Replace(
			string(raw),
			"be0a1d02d3fae2b9e69513f76bab1ae98f2981729ca6ed0ff78b08c644cf18df",
			"fd955c1b91ef90a070564314f9bc6c98443bc731c462191ebca2e5a1ec317c8c",
			1,
		)
		if tampered == string(raw) {
			t.Fatal("expected artifact-manifest.json to contain v0.6.0 cpython_wasm_sha256")
		}
		contractcheck.FailErr(t, "write wrong engine identity", os.WriteFile(artManifest, []byte(tampered), 0o644))
		t.Setenv(configlayout.EnvEngineRoot, wrongEngineRoot)
		if badSvc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()}); err == nil {
			_ = badSvc.Close(t.Context())
			t.Fatal("expected fail-closed error for wrong engine identity")
		}
	})
}
