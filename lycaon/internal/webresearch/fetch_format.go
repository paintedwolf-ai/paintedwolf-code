package webresearch

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// Small pages stay below the compaction chunk threshold.
	inlineFullMaxBytes = 8000
	// headLines is how many leading lines are shown verbatim alongside the map.
	headLines = 60
	// maxMapEntries caps the symbol map so orientation stays compact.
	maxMapEntries = 50
	// Sparse HTML may need client-side rendering.
	fetchThinTextMaxBytes = 300
)

// fetchThinNote is appended when an HTML page yields effectively no text.
const fetchThinNote = "note: page yielded almost no readable text — likely rendered client-side by JavaScript; re-fetching will not return more."

// FormatFetchResult shows small pages in full and maps larger pages, noting
// when the body was not cached for offset/limit paging.
func FormatFetchResult(res FetchURLResult, outline fileoutline.Result, cacheHit, cached bool) string {
	var b strings.Builder
	if res.Title != "" {
		fmt.Fprintf(&b, "# %s\n\n", res.Title)
	}

	if len(res.Text) <= inlineFullMaxBytes {
		// Small body: fully inline; nothing to page.
		b.WriteString(res.Text)
		if res.Markdown && res.Status >= 200 && res.Status < 300 &&
			len(strings.TrimSpace(res.Text)) < fetchThinTextMaxBytes {
			fmt.Fprintf(&b, "\n\n%s\n", fetchThinNote)
		}
		writeFooter(&b, res, 0)
		return b.String()
	}

	lines := strings.Split(res.Text, "\n")
	total := len(lines)
	verb := "fetched"
	if cacheHit {
		verb = "cache hit (not re-fetched)"
	}
	fmt.Fprintf(&b, "[%s] %s\n", verb, res.URL)
	writeFooter(&b, res, total)
	if cached {
		kept := "Full body cached."
		if res.Extent != "" {
			kept = "The part that was read is cached."
		}
		b.WriteString("\n" + kept + " Read any range with fetch_url(url, offset, limit) — 1-based lines, no re-download.\n")
	} else {
		b.WriteString("\nCache unavailable; paging with fetch_url(url, offset, limit) is not available for this response.\n")
	}
	writeOutlineMap(&b, outline, cached)

	head := lines
	if len(head) > headLines {
		head = head[:headLines]
	}
	fmt.Fprintf(&b, "\nhead (L1–%d of %d):\n", len(head), total)
	b.WriteString(strings.Join(head, "\n"))
	b.WriteString("\n")
	return b.String()
}

// writeOutlineMap locates sections for cached line paging.
func writeOutlineMap(b *strings.Builder, outline fileoutline.Result, cached bool) {
	if outline.Kind == api.OutlineKindLogDigest {
		if cached {
			fmt.Fprintf(b, "\nlog digest (format %s, %d/%d records parsed) — page clusters with fetch_url offset/limit\n",
				outline.LogDigest.Format, outline.LogDigest.ParsedCount, outline.LogDigest.RecordCount)
		} else {
			fmt.Fprintf(b, "\nlog digest (format %s, %d/%d records parsed)\n",
				outline.LogDigest.Format, outline.LogDigest.ParsedCount, outline.LogDigest.RecordCount)
		}
		return
	}
	if len(outline.Symbols) == 0 {
		return
	}
	syms := outline.Symbols
	truncated := false
	if len(syms) > maxMapEntries {
		syms = syms[:maxMapEntries]
		truncated = true
	}
	if cached {
		fmt.Fprintf(b, "\nmap (%s outline — fetch_url with offset/limit to read any range):\n", outline.Source)
	} else {
		fmt.Fprintf(b, "\nmap (%s outline):\n", outline.Source)
	}
	for _, s := range syms {
		fmt.Fprintf(b, "  L%-5d %s %s\n", s.Line, s.Kind, s.Name)
	}
	if truncated {
		if cached {
			b.WriteString("  … more — page later ranges with fetch_url offset/limit\n")
		} else {
			b.WriteString("  … more\n")
		}
	}
}

// FormatFetchRange renders a verbatim line range [offset, offset+limit) of a
// cached body, with 1-based line numbers so excerpts cite real lines.
func FormatFetchRange(res FetchURLResult, offset, limit int) string {
	url, lines := res.URL, strings.Split(res.Text, "\n")
	total := len(lines)
	if offset < 1 {
		offset = 1
	}
	start := offset - 1
	if start >= total {
		var b strings.Builder
		fmt.Fprintf(&b, "[%s] L%d is past end of body (%d lines).\n", url, offset, total)
		b.WriteString(extentLine(res))
		return b.String()
	}
	end := start + limit
	if limit <= 0 || end > total {
		end = total
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] lines %d–%d of %d\n", url, start+1, end, total)
	for i := start; i < end; i++ {
		fmt.Fprintf(&b, "%d|%s\n", i+1, lines[i])
	}
	b.WriteString(extentLine(res))
	return b.String()
}

func writeFooter(b *strings.Builder, res FetchURLResult, totalLines int) {
	b.WriteString("\n---\n")
	fmt.Fprintf(b, "status: %d", res.Status)
	if res.ContentType != "" {
		fmt.Fprintf(b, " | %s", res.ContentType)
	}
	if totalLines > 0 {
		fmt.Fprintf(b, " | %d lines, %d bytes", totalLines, len(res.Text))
	}
	b.WriteString("\n")
	b.WriteString(extentLine(res))
}

// extentLine says which part of the source the text covers, when not all.
func extentLine(res FetchURLResult) string {
	if res.Extent == "" {
		return ""
	}
	return "read: " + res.Extent + "\n"
}

func fetchResultCacheEntry(res FetchURLResult, ext string) tooloutput.FetchCacheEntry {
	return tooloutput.FetchCacheEntry{
		URL:         res.URL,
		Status:      res.Status,
		ContentType: res.ContentType,
		Title:       res.Title,
		Body:        res.Text,
		Ext:         ext,
		Markdown:    res.Markdown,
		Extent:      res.Extent,
	}
}

func fetchResultFromCache(entry tooloutput.FetchCacheEntry) FetchURLResult {
	return FetchURLResult{
		URL:         entry.URL,
		Status:      entry.Status,
		ContentType: entry.ContentType,
		Title:       entry.Title,
		Text:        entry.Body,
		Markdown:    entry.Markdown,
		Extent:      entry.Extent,
	}
}

func fetchCacheExt(res FetchURLResult) string {
	if res.Markdown {
		return "md"
	}
	// The declared media type selects the outline grammar for extensionless URLs.
	if jsonMediaType(res.ContentType) {
		return "json"
	}
	if _, ok := fetchDocumentFormat(res.ContentType, "", nil); ok {
		return "txt"
	}
	if u, err := url.Parse(res.URL); err == nil {
		if e := path.Ext(u.Path); len(e) > 1 {
			return e[1:]
		}
	}
	return "txt"
}
