package tooloutput

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// PromoteHighConflictHunkThreshold is the number of hunks above which the whole
// merged file is the better answer than a patch for each hunk.
const PromoteHighConflictHunkThreshold = 10

// MaxInlineConflictSummaryLines caps digest summary lines kept in coordinator-visible JSON.
const MaxInlineConflictSummaryLines = 8

// BuildConflictDigestRow builds one inline digest entry without serializing hunk bodies.
func BuildConflictDigestRow(
	path string,
	summary []string,
	hunks []api.WorkerMergeHunk,
	branchDelta, baseDelta string,
	tier api.WorkerPromoteConflictTier,
) api.WorkerPromoteConflictDigest {
	path = strings.TrimSpace(path)
	summary = capSummaryLines(summary, MaxInlineConflictSummaryLines)
	if len(summary) == 0 && len(hunks) > 0 {
		summary = hunkRangeSummary(hunks, MaxInlineConflictSummaryLines)
	}
	return api.WorkerPromoteConflictDigest{
		Path:         path,
		Summary:      summary,
		BranchDelta:  strings.TrimSpace(branchDelta),
		BaseDelta:    strings.TrimSpace(baseDelta),
		ConflictTier: tier,
	}
}

func capSummaryLines(lines []string, max int) []string {
	if max <= 0 || len(lines) <= max {
		return append([]string(nil), lines...)
	}
	out := append([]string(nil), lines[:max]...)
	return append(out, "…")
}

func hunkRangeSummary(hunks []api.WorkerMergeHunk, max int) []string {
	if len(hunks) == 0 {
		return nil
	}
	limit := max
	if limit <= 0 {
		limit = MaxInlineConflictSummaryLines
	}
	out := make([]string, 0, limit+1)
	for i, h := range hunks {
		if i >= limit {
			out = append(out, "…")
			break
		}
		end := h.EndLine
		if end <= 0 {
			end = h.StartLine
		}
		if end > h.StartLine {
			out = append(out, fmt.Sprintf("L%d-%d", h.StartLine, end))
			continue
		}
		out = append(out, fmt.Sprintf("L%d", h.StartLine))
	}
	return out
}
