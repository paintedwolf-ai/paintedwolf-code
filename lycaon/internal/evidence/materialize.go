package evidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// Span is a line-bounded excerpt within one path, materialized from ledger records.
// When Handle is set, Materialize reads only that record.
type Span struct {
	Handle     string
	Path       string
	LineRanges []LineRange
}

// Materialize returns verbatim body lines for span from the ledger snapshot.
func Materialize(ledger Ledger, span Span) []string {
	if handle := strings.TrimSpace(span.Handle); handle != "" {
		rec, ok := ResolveHandle(ledger, handle)
		if !ok {
			return nil
		}
		return materializeFromRecord(rec, span.LineRanges)
	}
	path := strings.TrimSpace(span.Path)
	if path == "" {
		return nil
	}
	for _, handle := range HandlesForPath(ledger, path) {
		if lines := materializeFromRecord(ledger.Handles[handle], span.LineRanges); len(lines) > 0 {
			return lines
		}
	}
	return nil
}

func materializeFromRecord(rec Record, want []LineRange) []string {
	if len(rec.Body) == 0 {
		return nil
	}
	if len(want) == 0 {
		return append([]string(nil), rec.Body...)
	}
	var out []string
	for _, chunk := range rec.Body {
		for _, line := range strings.Split(chunk, "\n") {
			n := lineNumberFromBodyLine(line)
			if n <= 0 {
				continue
			}
			for _, r := range want {
				if n >= r.Start && n <= r.End {
					out = append(out, line)
					break
				}
			}
		}
	}
	return out
}

func lineNumberFromBodyLine(line string) int {
	n, _, ok := hostmarker.ParseNumberedLine(line)
	if !ok || n <= 0 {
		return 0
	}
	return n
}
