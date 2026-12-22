package compaction

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// DetailedContinuationWindow is the smallest receiver window that gets the
// detailed representation.
const DetailedContinuationWindow = 16384

// ContinuationRenderBudget bounds continuation text for a receiver window.
func ContinuationRenderBudget(window int) int {
	return min(4096, max(192, window/8))
}

// RenderContinuation selects a representation within the receiver's budget.
func RenderContinuation(ctx context.Context, record *messageview.Continuation, recall bool, tokens int) (string, error) {
	budget := ContinuationRenderBudget(record.Window)
	if record.RenderTokens > 0 {
		budget = min(budget, record.RenderTokens)
	}
	if tokens > 0 {
		budget = min(budget, tokens)
	}
	for _, level := range messageview.ContinuationLevels() {
		if level == messageview.ContinuationLevelDetailed && record.Window > 0 && record.Window < DetailedContinuationWindow {
			continue
		}
		display := continuationDisplayFor(record, level, recall)
		text, err := display.fit(ctx, recall, budget)
		if err != nil {
			return "", err
		}
		if text != "" {
			record.Level = level
			return text, nil
		}
	}
	panic("unreachable continuation level")
}

type continuationDisplay struct {
	summary compactionSummary
	sources []CompactedSource
	total   int
}

func continuationDisplayFor(record *messageview.Continuation, level string, recall bool) continuationDisplay {
	summary := priorSummary(record)
	summary.ThroughOrd = record.ThroughOrd
	summary.SummaryThroughOrd = record.SummaryThroughOrd
	summary.ReferenceOnly = record.Reason == messageview.ContinuationReasonReferencesOnly
	summary.Level = level
	if !recall {
		summary.Reacquire = nil
	}
	limit := 16
	switch level {
	case messageview.ContinuationLevelCompact:
		summary.Facts = tailSummaryItems(summary.Facts, 2)
		summary.Completed = tailSummaryItems(summary.Completed, 1)
		summary.Reacquire = nil
		limit = 4
	case messageview.ContinuationLevelReferences:
		summary = compactionSummary{Level: level, ThroughOrd: record.ThroughOrd, ReferenceOnly: summary.ReferenceOnly}
		limit = 2
	}
	return continuationDisplay{
		summary: summary,
		sources: recoverySources(record.Sources, limit),
		total:   max(record.RemovedRows, len(record.Sources)),
	}
}

func (d continuationDisplay) fit(ctx context.Context, recall bool, budget int) (string, error) {
	fits := func(text string) bool {
		return tokenest.FromUnitCount(len(text), tokenest.DefaultDivisor) <= budget
	}
	base, err := d.render(ctx, recall, 0)
	if err != nil {
		return "", err
	}
	if !fits(base) {
		if d.summary.Level != messageview.ContinuationLevelReferences {
			return "", nil
		}
		for len(d.sources) > 0 {
			d.sources = d.sources[:len(d.sources)-1]
			base, err = d.render(ctx, recall, 0)
			if err != nil {
				return "", err
			}
			if fits(base) {
				break
			}
		}
		if !fits(base) {
			return base, nil
		}
	}
	described := d.describedIndices()
	for low, high := 1, len(described); low <= high; {
		count := low + (high-low)/2
		text, err := d.render(ctx, recall, count)
		if err != nil {
			return "", err
		}
		if fits(text) {
			base, low = text, count+1
		} else {
			high = count - 1
		}
	}
	return base, nil
}

// describedIndices returns indices of described sources ordered oldest-first so
// tight budgets drop descriptions from the oldest lines before dropping any line.
func (d continuationDisplay) describedIndices() []int {
	var indices []int
	for i, s := range d.sources {
		if s.hasDescription() {
			indices = append(indices, i)
		}
	}
	sort.SliceStable(indices, func(a, b int) bool {
		return d.sources[indices[a]].Ord < d.sources[indices[b]].Ord
	})
	return indices
}

func (d continuationDisplay) render(ctx context.Context, recall bool, describedCount int) (string, error) {
	sources := append([]CompactedSource(nil), d.sources...)
	described := d.describedIndices()
	if describedCount < len(described) {
		drop := len(described) - describedCount
		for _, idx := range described[:drop] {
			sources[idx] = sources[idx].withoutDescription()
		}
	}
	omitted := max(0, d.total-len(sources))
	return renderContinuation(ctx, d.summary, sources, recall, omitted)
}

// recoverySources keeps a bounded set of evidence and original-call addresses,
// carrying host-recorded description fields without duplicating any handle.
func recoverySources(rows []messageview.ContinuationSource, limit int) []CompactedSource {
	limit = max(2, limit)
	var out []CompactedSource
	seen := make(map[string]bool)
	seenHandles := make(map[string]bool)
	for _, singleEach := range []bool{true, false} {
		for _, allowRecall := range []bool{false, true} {
			for _, wantHandles := range []bool{true, false} {
				for step := 0; step < len(rows); step++ {
					i := step
					if !singleEach {
						i = len(rows) - 1 - step
					}
					row := rows[i]
					hasHandles := hasUnusedHandle(row.Handles, seenHandles)
					isRecall := row.Tool == toolcontract.ToolRecall
					if seen[row.MessageID] || row.MessageID == "" || isRecall != allowRecall || hasHandles != wantHandles || (!hasHandles && row.Tool == "" && !row.HasRecordedDetail()) {
						continue
					}
					seen[row.MessageID] = true
					handles := claimHandles(row.Handles, seenHandles)
					out = append(out, compactedSourceFrom(row, handles))
					if len(out) >= limit {
						return out
					}
					if singleEach {
						break
					}
				}
			}
		}
	}
	for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- {
		row := rows[i]
		if !seen[row.MessageID] && row.MessageID != "" {
			handles := claimHandles(row.Handles, seenHandles)
			out = append(out, compactedSourceFrom(row, handles))
			seen[row.MessageID] = true
		}
	}
	return out
}

func hasUnusedHandle(handles []string, seen map[string]bool) bool {
	for _, raw := range handles {
		h := strings.TrimSpace(raw)
		if h != "" && !seen[h] {
			return true
		}
	}
	return false
}

func claimHandles(handles []string, seen map[string]bool) []string {
	var claimed []string
	for _, raw := range handles {
		h := strings.TrimSpace(raw)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		claimed = append(claimed, h)
		if len(claimed) == 2 {
			break
		}
	}
	return claimed
}

func compactedSourceFrom(row messageview.ContinuationSource, handles []string) CompactedSource {
	src := CompactedSource{
		Handles:    handles,
		Tool:       row.Tool,
		MessageID:  row.MessageID,
		Ord:        row.Ord,
		Command:    row.Command,
		Conclusion: row.Conclusion,
	}
	if exec := row.Execution; exec != nil {
		src.Verdict = exec.SourceVerdict
		src.ProgramState = exec.ProgramState
		src.StopCode = exec.StopCode
		if exec.ExitCode != nil {
			code := *exec.ExitCode
			src.ExitCode = &code
		}
	}
	return src
}
