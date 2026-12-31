package evidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

const (
	VerifyReasonUnknownHandle   = "unknown_handle"
	VerifyReasonSourceWindow    = "invalid_source_window"
	VerifyReasonSourcePath      = "source_path_mismatch"
	VerifyReasonSourceRange     = "outside_delivered_range"
	VerifyReasonSourceExcerpt   = "source_excerpt_mismatch"
	VerifyReasonBodyUnavailable = "observation_body_unavailable"
)

func verifyDeliveredSource(rec Record, claim Claim) (bool, string) {
	fact := rec.SourceDelivery
	if fact == nil || fact.ResponseID == "" || fact.DeliveryID == "" || fact.StartLine < 1 || fact.EndLine < fact.StartLine || fact.EndLine-fact.StartLine != len(rec.Body)-1 {
		return false, VerifyReasonSourceWindow
	}
	if claim.Path != "" {
		if stored, ok := rec.storedPath(claim.Path); !ok || stored != NormalizeLedgerPath(rec.Path) {
			return false, VerifyReasonSourcePath
		}
	}
	excerpt := strings.TrimSpace(claim.Excerpt)
	if claim.Line > 0 {
		if claim.Line < fact.StartLine || claim.Line > fact.EndLine {
			return false, VerifyReasonSourceRange
		}
		if excerpt == "" {
			return true, ""
		}
		index := claim.Line - fact.StartLine
		if strings.Count(excerpt, "\n") >= len(rec.Body)-index {
			return false, VerifyReasonSourceRange
		}
		if deliveredExcerptAt(rec.Body, index, excerpt) || printedRowsAt(rec.Body, index, claim.Line, excerpt) || wholeLine(rec.Body[index], claim.Line, excerpt) {
			return true, ""
		}
		return false, VerifyReasonSourceExcerpt
	}
	if excerpt == "" {
		return true, ""
	}
	for index := range rec.Body {
		if deliveredExcerptAt(rec.Body, index, excerpt) {
			return true, ""
		}
	}
	return false, VerifyReasonSourceExcerpt
}

// The first match must begin on the cited line, within this observation.
func deliveredExcerptAt(lines []string, index int, excerpt string) bool {
	count := 1 + strings.Count(excerpt, "\n")
	if !ExcerptMeaningful(excerpt) || index < 0 || index >= len(lines) || count > len(lines)-index {
		return false
	}
	span := strings.Join(lines[index:index+count], "\n")
	position := strings.Index(span, excerpt)
	return position >= 0 && position <= len(lines[index])
}

// printedRowsAt reports whether the excerpt repeats rows as the host prints them,
// each under its own line number, from line on. Without the numbers their text is
// held to the same rule as any excerpt.
func printedRowsAt(lines []string, index, line int, excerpt string) bool {
	rows := strings.Split(excerpt, "\n")
	for i, row := range rows {
		n, text, numbered := hostmarker.ParseNumberedLine(row)
		if !numbered || n != line+i {
			return false
		}
		rows[i] = text
	}
	text := strings.Join(rows, "\n")
	return strings.TrimSpace(text) != "" && deliveredExcerptAt(lines, index, text)
}

// wholeLine reports whether the excerpt is all the text of the cited line. Such a
// quotation identifies its place however short the line is.
func wholeLine(content string, line int, excerpt string) bool {
	content, excerpt = strings.TrimSpace(content), strings.TrimSpace(excerpt)
	if n, text, numbered := hostmarker.ParseNumberedLine(excerpt); numbered && n == line && excerpt != content {
		excerpt = strings.TrimSpace(text)
	}
	return excerpt != "" && excerpt == content
}
