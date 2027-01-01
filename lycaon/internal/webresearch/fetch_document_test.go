package webresearch

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptattach/docformat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// reportPDF builds a PDF whose pages say pages, with padding bytes of other
// content, as pictures would be.
func reportPDF(pages []string, padding int) string {
	var b bytes.Buffer
	var offsets []int
	object := func(body string) {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	b.WriteString("%PDF-1.4\n")
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 5+2*i)
	}
	object("<< /Type /Catalog /Pages 2 0 R >>")
	object(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)))
	object("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	object(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", padding, strings.Repeat("x", padding)))
	for i, text := range pages {
		object(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources << /Font << /F1 3 0 R >> >> >>", 6+2*i))
		show := ""
		if text != "" {
			show = fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
		}
		object(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(show), show))
	}
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, start)
	return b.String()
}

func fetchWith(t *testing.T, contentType, body string, change func(*FetchReadLimits)) (string, fetchURLToolArgs, error) {
	t.Helper()
	testutil.IsolateHome(t)
	limits := DefaultFetchURLLimits()
	if change != nil {
		change(&limits.Read)
	}
	args := fetchURLToolArgs{Crawler: newTestCrawler(), Budget: NewFetchBudget(limits), URL: testHTTPServer(t, contentType, body)}
	out, _, err := fetchURLTool(t.Context(), args)
	return out, args, err
}

// A yearly report with many megabytes of pictures is read, live and by line.
func TestFetchURLReadsALargeReport(t *testing.T) {
	out, args, err := fetchWith(t, "application/pdf", reportPDF([]string{"Opening letter", "Income statement", "Closing notes"}, 8<<20), nil)
	testutil.FailErr(t, "fetch report", err)
	args.Offset, args.Limit = 1, 100
	paged, fetched, err := fetchURLTool(t.Context(), args)
	testutil.FailErr(t, "page report", err)
	if fetched != nil {
		t.Error("paging downloaded the report again")
	}
	for _, page := range []string{"Opening letter", "Income statement", "Closing notes"} {
		if !strings.Contains(out, page) || !strings.Contains(paged, page) {
			t.Errorf("page %q is missing: first %q, paged %q", page, out, paged)
		}
	}
}

// Reading a part names the part, also when it comes from the cache.
func TestFetchURLNamesThePartItRead(t *testing.T) {
	for name, tc := range map[string]struct {
		contentType, body string
		change            func(*FetchReadLimits)
		extent, has, not  string
	}{
		"pages": {
			"application/pdf", reportPDF([]string{"Opening letter", "Income statement", "Closing notes"}, 0),
			func(l *FetchReadLimits) { l.Document.MaxPages = 2 }, "pages 1-2 of 3", "Income statement", "Closing notes",
		},
		"pages and their text": {
			"application/pdf", reportPDF([]string{"Opening letter", "Income statement", "Closing notes"}, 0),
			func(l *FetchReadLimits) { l.Document.MaxPages, l.Document.MaxExtractedBytes = 2, 10 }, "the first 10 bytes of the text of pages 1-2 of 3", "Opening", "statement",
		},
		"text": {
			"text/plain", "first words " + strings.Repeat("x", 2000) + " last words",
			func(l *FetchReadLimits) { l.MaxBody = 1000 }, "the first 1000 bytes", "first words", "last words",
		},
		"page": {
			"text/html", "<html><body><p>first words</p>" + strings.Repeat("<p>x</p>", 300) + "<p>last words</p></body></html>",
			func(l *FetchReadLimits) { l.MaxHTML = 1000 }, "the first 1000 bytes", "first words", "last words",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, args, err := fetchWith(t, tc.contentType, tc.body, tc.change)
			testutil.FailErr(t, "fetch", err)
			again, _, err := fetchURLTool(t.Context(), args)
			testutil.FailErr(t, "fetch from the cache", err)
			args.Offset, args.Limit = 1, 5
			paged, _, err := fetchURLTool(t.Context(), args)
			testutil.FailErr(t, "page", err)
			for _, got := range []string{out, again, paged} {
				if !strings.Contains(got, tc.extent) || strings.Contains(got, tc.not) {
					t.Errorf("result does not name its part %q: %q", tc.extent, got)
				}
			}
			if !strings.Contains(out, tc.has) {
				t.Errorf("result lacks %q: %q", tc.has, out)
			}
		})
	}
}

// What cannot be read is refused with its own reason and number.
func TestFetchURLSaysWhyADocumentWasNotRead(t *testing.T) {
	sheets := spreadsheet(t, 3)
	for reason, tc := range map[string]struct {
		contentType, body string
		change            func(*FetchReadLimits)
		facts             map[string]any
	}{
		"document_without_text":       {"application/pdf", reportPDF([]string{"", ""}, 0), nil, map[string]any{"document_count": 2, "document_units": "pages"}},
		"document_start_without_text": {"application/pdf", reportPDF([]string{"", "", "Closing notes"}, 0), func(l *FetchReadLimits) { l.Document.MaxPages = 2 }, map[string]any{"document_read": 2, "document_count": 3, "document_units": "pages"}},
		"document_unreadable":         {"application/pdf", "%PDF-1.4\nnothing that a reader could follow", nil, nil},
		"document_too_long":           {docformat.MIME(docformat.ODS), sheets, func(l *FetchReadLimits) { l.Document.MaxPages = 2 }, map[string]any{"document_count": int64(3), "document_limit": int64(2), "document_units": "sheets"}},
		"document_part_too_large":     {docformat.MIME(docformat.ODS), sheets, func(l *FetchReadLimits) { l.Document.MaxBodyBytes = int64(len(sheets)) }, map[string]any{"document_limit": int64(len(sheets))}},
		"document_expands":            {docformat.MIME(docformat.ODS), sheets, func(l *FetchReadLimits) { l.Document.MaxExpansionRatio = 1 }, map[string]any{"document_limit": int64(1)}},
	} {
		_, _, err := fetchWith(t, tc.contentType, tc.body, tc.change)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.FetchUrlTypeUnsupported || reject.Data["reason"] != reason {
			t.Errorf("%s: err = %v", reason, err)
			continue
		}
		for fact, want := range tc.facts {
			if reject.Data[fact] != want {
				t.Errorf("%s: %s = %v, want %v", reason, fact, reject.Data[fact], want)
			}
		}
	}
	_, _, err := fetchWith(t, "application/pdf", reportPDF([]string{"Opening letter"}, 4096), func(l *FetchReadLimits) { l.MaxBody = 2048 })
	var tooLarge FetchBodyTooLargeError
	if !errors.As(err, &tooLarge) || tooLarge.Limit != 2048 {
		t.Errorf("report over the limit: err = %v", err)
	}
}

// A declared text that begins like a document is read as a document if it is
// one, and otherwise as the text it says it is.
func TestFetchURLReadsATextThatBeginsLikeADocument(t *testing.T) {
	for name, tc := range map[string]struct{ contentType, body, has string }{
		"a PDF sent as text": {"text/plain", reportPDF([]string{"Opening letter"}, 0), "Opening letter"},
		"notes about PDF":    {"text/plain", "%PDF-1.4 is how such a file begins.", "is how such a file begins"},
		"an HTML page":       {"text/html", "%PDF-1.4 <p>is how such a file begins.</p>", "is how such a file begins"},
	} {
		out, args, err := fetchWith(t, tc.contentType, tc.body, nil)
		testutil.FailErr(t, name, err)
		again, _, err := fetchURLTool(t.Context(), args)
		testutil.FailErr(t, name+" from the cache", err)
		if !strings.Contains(out, tc.has) || !strings.Contains(again, tc.has) {
			t.Errorf("%s: %q, then %q", name, out, again)
		}
	}
	long := "%PDF-1.4 is how such a file begins. " + strings.Repeat("x", 2000)
	out, _, err := fetchWith(t, "text/plain", long, func(l *FetchReadLimits) { l.MaxBody = 1000 })
	testutil.FailErr(t, "long text", err)
	if !strings.Contains(out, "the first 1000 bytes") {
		t.Errorf("long text does not name its part: %q", out)
	}
}

func spreadsheet(t *testing.T, sheets int) string {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	w, err := zw.Create("content.xml")
	testutil.FailErr(t, "create content", err)
	table := `<table:table><table:table-row><table:table-cell><text:p>` + strings.Repeat("amount ", 200) + `</text:p></table:table-cell></table:table-row></table:table>`
	_, err = fmt.Fprintf(w, `<office:document-content xmlns:office="o" xmlns:table="t" xmlns:text="x">%s</office:document-content>`, strings.Repeat(table, sheets))
	testutil.FailErr(t, "write content", err)
	testutil.FailErr(t, "close spreadsheet", zw.Close())
	return b.String()
}
