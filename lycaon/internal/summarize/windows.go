package summarize

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// symbolWindowLines extracts a source window starting at a definition line from
// the candidate's gathered head, with an optional pre-split head (same file
// reused across many defs in one assemble pass). Returns ok=false when the
// symbol line falls outside the gathered head span.
func symbolWindowLines(d DefinitionItem, windowLines int, lines []string) (PackWindow, bool) {
	if windowLines <= 0 {
		windowLines = DefaultCaps().Gather.SymbolWindowLines
	}
	if d.Head == "" || d.Line <= 0 {
		return PackWindow{}, false
	}
	start := d.StartLine
	if start <= 0 {
		start = 1
	}
	if lines == nil {
		lines = strings.Split(d.Head, "\n")
	}
	// A final newline ends the last line; it does not start another.
	if n := len(lines); n > 0 && lines[n-1] == "" && strings.HasSuffix(d.Head, "\n") {
		lines = lines[:n-1]
	}
	endHead := start + len(lines) - 1
	if d.Line < start || d.Line > endHead {
		return PackWindow{}, false
	}
	wStart := d.Line
	wEnd := min(endHead, wStart+windowLines-1)
	if d.EndLine >= wStart {
		wEnd = min(wEnd, d.EndLine)
	}
	body := strings.Join(lines[wStart-start:wEnd-start+1], "\n")
	return PackWindow{
		Inline:    d.FileKind == StructureKindInline,
		Path:      d.RelPath,
		StartLine: wStart,
		EndLine:   wEnd,
		Symbol:    d.Name,
		Body:      numberWindowBody(body, wStart),
		RootID:    d.RootID,
		ScopeRel:  d.ScopeRel,
	}, true
}

func numberWindowBody(body string, startLine int) string {
	if startLine <= 0 {
		startLine = 1
	}
	lines := strings.Split(body, "\n")
	return hostmarker.FormatNumberedLines(lines, startLine)
}

// mergeOverlappingWindows collapses adjacent/overlapping windows in the same
// file into a single span (keeps first symbol name as label).
func mergeOverlappingWindows(windows []PackWindow) []PackWindow {
	if len(windows) < 2 {
		return windows
	}
	byPath := map[string][]PackWindow{}
	order := []string{}
	for _, w := range windows {
		if _, ok := byPath[w.Path]; !ok {
			order = append(order, w.Path)
		}
		byPath[w.Path] = append(byPath[w.Path], w)
	}
	var out []PackWindow
	for _, path := range order {
		group := byPath[path]
		sort.SliceStable(group, func(i, j int) bool {
			return group[i].StartLine < group[j].StartLine
		})
		cur := group[0]
		for _, next := range group[1:] {
			if next.StartLine <= cur.EndLine+1 {
				if next.EndLine > cur.EndLine {
					// Extend body by appending unseen tail lines.
					cur.Body = mergeWindowBodies(cur, next)
					cur.EndLine = next.EndLine
				}
				continue
			}
			out = append(out, cur)
			cur = next
		}
		out = append(out, cur)
	}
	return out
}

// mergeWindowBodies keeps a's rows and appends b's rows past a's last line, so
// adjacent and overlapping windows join on row boundaries.
func mergeWindowBodies(a, b PackWindow) string {
	rows := strings.Split(a.Body, "\n")
	for _, row := range strings.Split(b.Body, "\n") {
		if n, _, ok := hostmarker.ParseNumberedLine(row); ok && n > a.EndLine {
			rows = append(rows, row)
		}
	}
	return strings.Join(rows, "\n")
}
