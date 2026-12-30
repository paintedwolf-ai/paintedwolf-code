package worker

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/linediff"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

func conflictSectionsToHunks(sections []checkpoint.ConflictSection) []api.WorkerMergeHunk {
	if len(sections) == 0 {
		return nil
	}
	hunks := make([]api.WorkerMergeHunk, len(sections))
	for i, s := range sections {
		hunks[i] = api.WorkerMergeHunk{
			StartLine: s.StartLine,
			EndLine:   s.EndLine,
			Base:      s.Base,
			Primary:   s.Target,
			Branch:    s.Worker,
		}
	}
	return hunks
}

func splitDeltaLines(s string) []string {
	if s == "" {
		return nil
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	parts := strings.Split(normalized, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

const (
	promoteBranchDeltaMaxBytes = 4096
	promoteBranchDeltaTooLarge = "change too large to list line by line"
)

// BranchDelta renders a primary→branch line diff using linediff, bounded to
// promoteBranchDeltaMaxBytes on a whole-character boundary.
func BranchDelta(primary, branch string) string {
	if primary == branch {
		return ""
	}
	pLines := splitDeltaLines(primary)
	bLines := splitDeltaLines(branch)
	ops, err := linediff.Script(pLines, bLines, nil, linediff.MaxCells)
	if err != nil {
		return promoteBranchDeltaTooLarge
	}
	var out strings.Builder
	truncated := false
	for _, op := range ops {
		switch op.Tag {
		case '-':
			if out.Len() > promoteBranchDeltaMaxBytes {
				truncated = true
				break
			}
			out.WriteString("- " + pLines[op.Old] + "\n")
		case '+':
			if out.Len() > promoteBranchDeltaMaxBytes {
				truncated = true
				break
			}
			out.WriteString("+ " + bLines[op.New] + "\n")
		default:
			continue
		}
		if truncated {
			break
		}
	}
	raw := strings.TrimSpace(out.String())
	if truncated || len(raw) > promoteBranchDeltaMaxBytes {
		return strings.TrimSpace(runeclamp.CutBytes(raw, promoteBranchDeltaMaxBytes)) + "\n…"
	}
	return raw
}

func buildConflictSummary(c PromoteConflict) []string {
	var out []string
	maxLines := tooloutput.MaxInlineConflictSummaryLines
	for i, h := range c.Hunks {
		if i >= maxLines {
			out = append(out, "…")
			break
		}
		if line := formatHunkSummaryLine(h); line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		if delta := strings.TrimSpace(BranchDelta(c.Primary, c.Branch)); delta != "" {
			for i, line := range strings.Split(delta, "\n") {
				if i >= maxLines-1 {
					out = append(out, "…")
					break
				}
				line = strings.TrimSpace(line)
				if line != "" {
					out = append(out, line)
				}
			}
		}
	}
	return out
}

func formatHunkSummaryLine(h api.WorkerMergeHunk) string {
	end := h.EndLine
	if end <= 0 {
		end = h.StartLine
	}
	rangeLabel := fmt.Sprintf("L%d", h.StartLine)
	if end > h.StartLine {
		rangeLabel = fmt.Sprintf("L%d-%d", h.StartLine, end)
	}
	var parts []string
	if line := strings.TrimSpace(h.Primary); line != "" {
		parts = append(parts, "primary: "+truncateConflictLine(line))
	}
	if line := strings.TrimSpace(h.Branch); line != "" {
		parts = append(parts, "branch: "+truncateConflictLine(line))
	}
	if len(parts) == 0 {
		return rangeLabel
	}
	return rangeLabel + ": " + strings.Join(parts, " | ")
}

func truncateConflictLine(s string) string {
	const maxBytes = 120
	return runeclamp.ClampBytes(strings.TrimSpace(s), maxBytes)
}
