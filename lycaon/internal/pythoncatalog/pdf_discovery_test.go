package pythoncatalog

import (
	"slices"
	"strings"
	"testing"
)

func TestPDFTargetedHelpAndTokenOrderIndependence(t *testing.T) {
	t.Parallel()
	m := DefaultLaunchManifest()

	pdfCases := []struct {
		query     string
		wantMatch []string
		wantOmit  []string
	}{
		{
			query:     "make a PDF report",
			wantMatch: []string{"(fpdf2)", "DejaVuSans.ttf"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)", "(python-pptx)"},
		},
		{
			query:     "make a report in PDF",
			wantMatch: []string{"(fpdf2)", "DejaVuSans.ttf"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)", "(python-pptx)"},
		},
		{
			query:     "report in PDF make a",
			wantMatch: []string{"(fpdf2)", "DejaVuSans.ttf"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)"},
		},
		{
			query:     "PDF report",
			wantMatch: []string{"(fpdf2)", "(pypdf-inspect-pdf)", "fpdf2 2.9.0"},
			wantOmit:  []string{"(pypdf-merge-pdf)"},
		},
		{
			query:     "report PDF",
			wantMatch: []string{"(fpdf2)", "(pypdf-inspect-pdf)"},
			wantOmit:  []string{"(pypdf-merge-pdf)"},
		},
		{
			query:     "DejaVuSans report",
			wantMatch: []string{"(fpdf2)"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)"},
		},
		{
			query:     "inspect PDF links",
			wantMatch: []string{"(pypdf-inspect-pdf)", "PdfReader('report.pdf')", "/Annots", "/Link", "/URI"},
			wantOmit:  []string{"(pypdf-merge-pdf)", "PdfWriter", "merged.pdf", "(fpdf2)"},
		},
		{
			query:     "verify PDF report",
			wantMatch: []string{"(pypdf-inspect-pdf)", "PdfReader('report.pdf')", "page_count", "/URI"},
			wantOmit:  []string{"(pypdf-merge-pdf)", "PdfWriter", "merged.pdf", "(fpdf2)"},
		},
		{
			query:     "links PDF inspect",
			wantMatch: []string{"(pypdf-inspect-pdf)", "/URI"},
			wantOmit:  []string{"(pypdf-merge-pdf)", "PdfWriter"},
		},
		{
			query:     "merge PDF",
			wantMatch: []string{"(pypdf-merge-pdf)", "PdfWriter", "merged.pdf", "pypdf"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(fpdf2)"},
		},
		{
			query:     "PDF merge",
			wantMatch: []string{"(pypdf-merge-pdf)", "PdfWriter", "merged.pdf"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(fpdf2)"},
		},
		{
			query:     "fpdf",
			wantMatch: []string{"(fpdf2)", "from fpdf import FPDF"},
			wantOmit:  []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)"},
		},
		{
			query:     "pypdf",
			wantMatch: []string{"(pypdf-inspect-pdf)", "(pypdf-merge-pdf)", "from pypdf import PdfReader", "from pypdf import PdfWriter"},
			wantOmit:  []string{"(fpdf2)"},
		},
		// Punctuated package identifiers preserved through exact/substring match first.
		{
			query:     "ruamel.yaml",
			wantMatch: []string{"(ruamel-duplicate-yaml)", "ruamel.yaml"},
			wantOmit:  []string{"(fpdf2)"},
		},
		{
			query:     "lxml.etree",
			wantMatch: []string{"(lxml)", "etree"},
			wantOmit:  []string{"(fpdf2)"},
		},
		{
			query:     "read .xls",
			wantMatch: []string{"(xlrd)", "xlrd"},
			wantOmit:  []string{"(fpdf2)"},
		},
	}

	for _, tc := range pdfCases {
		got := RenderTargetedHelp(m, tc.query, false)
		for _, want := range tc.wantMatch {
			if !strings.Contains(got, want) {
				t.Errorf("RenderTargetedHelp(%q) missing %q:\n%s", tc.query, want, got)
			}
		}
		for _, omit := range tc.wantOmit {
			if strings.Contains(got, omit) {
				t.Errorf("RenderTargetedHelp(%q) unexpectedly included %q:\n%s", tc.query, omit, got)
			}
		}
	}

	// Explicit ReportLab and Platypus queries are now available in the combined PDF03 image.
	for _, query := range []string{"reportlab", "Platypus"} {
		got := RenderTargetedHelp(m, query, false)
		if !strings.Contains(got, "(reportlab)") || !strings.Contains(got, "repeatRows=1") {
			t.Errorf("RenderTargetedHelp(%q) expected ReportLab example, got:\n%s", query, got)
		}
	}

	// Words that the query adds do not hide what it asks for.
	for _, query := range []string{"--help-topic make a PDF report", "make a one-page PDF report with fpdf2", "generate fpdf2"} {
		got := RenderTargetedHelp(m, query, false)
		if !strings.Contains(got, "(fpdf2)") || strings.Contains(got, "(python-pptx)") {
			t.Errorf("RenderTargetedHelp(%q) does not lead to fpdf2 alone:\n%s", query, got)
		}
	}

	// Unrelated, partial-token and common words share nothing that tells.
	noMatchQueries := []string{
		"kubernetes deploy",
		"pd rep",
		"with and",
	}
	for _, query := range noMatchQueries {
		got := RenderTargetedHelp(m, query, false)
		if !strings.HasPrefix(got, "No matching Portable Python package or example.") {
			t.Errorf("RenderTargetedHelp(%q) expected no match, got:\n%s", query, got)
		}
	}
}

func TestPDFTargetedHelpRetainsManifestFilter(t *testing.T) {
	t.Parallel()
	m := DefaultLaunchManifest()
	filtered := m
	filtered.Distributions = slices.DeleteFunc(slices.Clone(m.Distributions), func(d DistributionRecord) bool {
		return d.NormalizedName == "fpdf2" || d.NormalizedName == "pypdf" || d.NormalizedName == "reportlab"
	})

	for _, query := range []string{"make a PDF report", "make a report in PDF", "PDF report", "inspect PDF links", "verify PDF report", "merge PDF", "PDF merge", "reportlab", "Platypus"} {
		got := RenderTargetedHelp(filtered, query, false)
		if strings.Contains(got, "(fpdf2)") || strings.Contains(got, "(pypdf-") || strings.Contains(got, "(reportlab)") {
			t.Errorf("RenderTargetedHelp(without pdf pkgs, %q) leaked unavailable package:\n%s", query, got)
		}
	}

	// Non-PDF queries continue to work identically.
	got := RenderTargetedHelp(filtered, "resize an image", false)
	if !strings.Contains(got, "(pillow)") {
		t.Errorf("RenderTargetedHelp(without pdf pkgs, 'resize an image') missing pillow:\n%s", got)
	}
}
