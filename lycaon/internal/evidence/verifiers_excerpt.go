package evidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// normalizeForExcerptMatch drops rendered line numbers and whitespace layout,
// so an excerpt copied from a numbered read compares against the line text.
func normalizeForExcerptMatch(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if _, text, ok := hostmarker.ParseNumberedLine(line); ok {
			lines[i] = text
		}
	}
	return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
}

// DecodeEscapedExcerpt interprets literal \n and \t escape pairs as line break
// and tab. It returns ("", false) when excerpt contains neither escape pair.
func DecodeEscapedExcerpt(excerpt string) (string, bool) {
	if !strings.Contains(excerpt, `\n`) && !strings.Contains(excerpt, `\t`) {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(excerpt))
	changed := false
	for i := 0; i < len(excerpt); i++ {
		if excerpt[i] == '\\' && i+1 < len(excerpt) {
			switch excerpt[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				changed = true
				continue
			case 't':
				b.WriteByte('\t')
				i++
				changed = true
				continue
			}
		}
		b.WriteByte(excerpt[i])
	}
	if !changed {
		return "", false
	}
	return b.String(), true
}

// ExcerptMeaningful reports whether an excerpt is long enough to identify a
// span; an absent excerpt makes no claim and passes.
func ExcerptMeaningful(excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" {
		return true
	}
	return len(excerpt) >= EvidenceMinMeaningfulSpan
}

func excerptInRecordBodies(rec Record, excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" {
		return true
	}
	if !ExcerptMeaningful(excerpt) {
		return false
	}
	needle := normalizeForExcerptMatch(excerpt)
	if needle == "" {
		return false
	}
	for _, body := range rec.Body {
		if strings.Contains(normalizeForExcerptMatch(body), needle) {
			return true
		}
	}
	if rec.grepLines != nil {
		for _, byLine := range rec.grepLines {
			for _, content := range byLine {
				if strings.Contains(normalizeForExcerptMatch(content), needle) {
					return true
				}
			}
		}
	}
	return false
}
