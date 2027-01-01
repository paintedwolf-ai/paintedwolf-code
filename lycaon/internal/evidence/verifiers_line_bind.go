package evidence

import (
	"cmp"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/toolpresentation"
)

// claimedPath returns the stored key a claim's ledger key names on rec. A claim
// without a path means the record's primary path. It reports false when rec did
// not observe the path.
func claimedPath(rec Record, claimPath string) (string, bool) {
	if NormalizeLedgerPath(claimPath) == "" {
		stored := NormalizeLedgerPath(rec.Path)
		return stored, stored != ""
	}
	return rec.storedPath(claimPath)
}

func lineContentIndex(rec Record, claimPath string) map[int]string {
	stored, observed := claimedPath(rec, claimPath)
	primary := observed && NormalizeLedgerPath(rec.Path) == stored
	idx := map[int]string{}
	if fact := rec.SourceDelivery; fact != nil {
		if !primary && (rec.Path != "" || claimPath != "") {
			return nil
		}
		for i, line := range rec.Body {
			idx[fact.StartLine+i] = line
		}
		return idx
	}
	if rec.SourceTool == toolpresentation.ReleasedSourceHistory {
		if lines, projected := sourceHistoryLineIndex(rec, cmp.Or(stored, NormalizeLedgerPath(claimPath))); projected {
			return lines
		}
	}
	if !rec.Survey && (primary || rec.Path == "" && claimPath == "") && len(rec.LineRanges) == 1 {
		lr := rec.LineRanges[0]
		if lr.Start > 0 && lr.End >= lr.Start {
			var lines []string
			for _, body := range rec.Body {
				lines = append(lines, strings.Split(body, "\n")...)
			}
			if len(lines) == lr.End-lr.Start+1 {
				allNumberedInRange := true
				for i, text := range lines {
					if strings.TrimSpace(text) == "" {
						continue
					}
					n, _, ok := hostmarker.ParseNumberedLine(text)
					if !ok || n != lr.Start+i {
						allNumberedInRange = false
						break
					}
				}
				if !allNumberedInRange {
					for i, text := range lines {
						idx[lr.Start+i] = text
					}
					return idx
				}
			}
		}
	}
	for _, body := range rec.Body {
		for _, line := range strings.Split(body, "\n") {
			n, text, ok := hostmarker.ParseNumberedLine(line)
			if !ok || n <= 0 {
				continue
			}
			idx[n] = text
		}
	}
	if observed {
		if byLine, ok := rec.grepLines[stored]; ok {
			for line, content := range byLine {
				if line > 0 {
					idx[line] = content
				}
			}
		}
	}
	if len(idx) == 0 {
		return nil
	}
	return idx
}

// LineAt returns what rec showed at a line of path.
func (rec Record) LineAt(path string, line int) (string, bool) {
	text, ok := lineContentIndex(rec, path)[line]
	return text, ok
}

// excerptLinesNormalized returns the excerpt's non-empty lines in match form.
func excerptLinesNormalized(excerpt string) []string {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(excerpt, "\n") {
		n := normalizeForExcerptMatch(line)
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

func excerptAtCitedLine(rec Record, claimPath string, line int, excerpt string, window int) bool {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" || line <= 0 {
		return false
	}
	idx := lineContentIndex(rec, claimPath)
	if idx == nil {
		return false
	}
	if wholeLine(idx[line], line, excerpt) {
		return true
	}
	exLines := excerptLinesNormalized(excerpt)
	if len(exLines) == 0 || !ExcerptMeaningful(excerpt) {
		return false
	}
	if window < 0 {
		window = 0
	}
	// Counting by offset keeps a line near the integer limit from wrapping.
	for offset := -window; offset <= window; offset++ {
		anchor := line + offset
		if anchor <= 0 {
			continue
		}
		if !excerptLinesMatchAtAnchor(idx, anchor, exLines) {
			continue
		}
		return true
	}
	return false
}

func excerptLinesMatchAtAnchor(idx map[int]string, anchor int, exLines []string) bool {
	for k, want := range exLines {
		line := anchor + k
		content, ok := idx[line]
		if !ok {
			return false
		}
		got := normalizeForExcerptMatch(content)
		if !strings.Contains(got, want) {
			return false
		}
	}
	return true
}

// ReanchorExcerptInHandle counts positive lines in handle where excerpt matches.
// It returns (anchor, 1) for a unique match, (0, 0) when absent or invalid, and
// (0, count) with count >= 2 when excerpt matches on multiple lines.
func ReanchorExcerptInHandle(ev Ledger, handle, path, excerpt string) (int, int) {
	rec, ok := ResolveHandle(ev, handle)
	if !ok || rec.SupersededBy != "" || ev.BodyUnavailable(handle) {
		return 0, 0
	}
	anchors := ExcerptAnchors(rec, path, excerpt)
	if len(anchors) == 1 {
		return anchors[0], 1
	}
	return 0, len(anchors)
}

func reanchorExcerpt(ev Ledger, path string, excerpt string) (int, string, bool) {
	excerpt = strings.TrimSpace(excerpt)
	if len(excerpt) < EvidenceMinMeaningfulSpan || path == "" || ev.ByPath == nil {
		return 0, "", false
	}
	exLines := excerptLinesNormalized(excerpt)
	if len(exLines) == 0 {
		return 0, "", false
	}
	matched := map[int]string{}
	for _, h := range HandlesForPath(ev, path) {
		rec, ok := ResolveHandle(ev, h)
		if !ok || rec.SupersededBy != "" {
			continue
		}
		idx := lineContentIndex(rec, path)
		if idx == nil {
			continue
		}
		for line := range idx {
			matches := excerptLinesMatchAtAnchor(idx, line, exLines)
			if rec.SourceDelivery != nil {
				matches, _ = verifyDeliveredSource(rec, Claim{Path: path, Line: line, Excerpt: excerpt})
			}
			if line > 0 && matches {
				if _, exists := matched[line]; !exists {
					matched[line] = h
				}
			}
		}
	}
	if len(matched) == 1 {
		for line, h := range matched {
			return line, h, true
		}
	}
	return 0, "", false
}

// FormatReadBodyForVerification numbers a whole file from line one, as a read
// of that file would have shown it.
func FormatReadBodyForVerification(content string) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" && strings.HasSuffix(content, "\n") {
		lines = lines[:n-1]
	}
	return hostmarker.FormatNumberedLines(lines, 1)
}
