package compaction

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// SummaryBudget resolves the utility model independently of the receiver.
type SummaryBudget struct{ Input, Output int }

type summaryBudgetSource interface {
	SummaryBudget(context.Context) SummaryBudget
}

func (c *SimpleCompactor) summaryBudget(ctx context.Context) SummaryBudget {
	budget := SummaryBudget{Input: c.cfg.SummaryInputTokens, Output: c.cfg.SummaryOutputTokens}
	if source, ok := c.summary.(summaryBudgetSource); ok {
		resolved := source.SummaryBudget(ctx)
		if resolved.Input > 0 {
			budget.Input = min(budget.Input, resolved.Input)
		}
		if resolved.Output > 0 {
			budget.Output = min(budget.Output, resolved.Output)
		}
	}
	return budget
}

// summarizePrefix accounts for every source even when synthesis is unavailable.
func (c *SimpleCompactor) summarizePrefix(ctx context.Context, info SessionInfo, prefix []ContextMessage, beforeCall func(context.Context) error) (compactionSummary, []messageview.ContinuationSource, error) {
	summary := priorSummary(info.PriorContinuation)
	prefix, err := synthesisPrefix(ctx, info, prefix)
	if err != nil {
		return summary, nil, err
	}
	sources, rows, sourceErr := prepareContinuationSources(prefix)
	if sourceErr != nil {
		return summary, sources, sourceErr
	}
	if len(rows) == 0 {
		return summary, sources, nil
	}
	if c.summary == nil {
		return summary, sources, fmt.Errorf("summarizer unavailable")
	}
	system, err := guidance.RenderCompactionSystemPrompt(ctx, guidance.CompactionSessionSummarySystemRef)
	if err != nil {
		return summary, sources, err
	}
	budget := c.summaryBudget(ctx)
	calls := 0
	cursor := summaryPageCursor{partNumber: 1}
	evictedRow := make([]bool, len(sources))
	for cursor.rowIndex < len(rows) && calls < c.cfg.ChunkMaxPerPass {
		info.PriorContinuation = &messageview.Continuation{Summary: summaryRecord(summary)}
		inputBudget := budget.Input
		accepted := false
		for attempt := 0; attempt < 2 && calls < c.cfg.ChunkMaxPerPass; attempt++ {
			page, buildErr := buildCompactionPage(ctx, info, rows, cursor, inputBudget, c.cfg.SummaryMessageTokens)
			if buildErr != nil {
				err = buildErr
				break
			}
			if beforeCall != nil {
				if err := beforeCall(ctx); err != nil {
					return compactionSummary{}, nil, err
				}
			}
			calls++
			callCtx := WithSummaryFormat(ctx)
			kind := modelcall.ProducerCompactionInitial
			if attempt > 0 {
				kind = modelcall.ProducerCompactionRetry
			} else if existing := modelcall.SessionProducerKindFromContext(ctx); existing != "" {
				kind = existing
			}
			callCtx = modelcall.WithSessionProducerKind(callCtx, kind)
			raw, callErr := c.summary.Summarize(callCtx, system, page.Text, budget.Output)
			if ctx.Err() != nil {
				return summary, sources, ctx.Err()
			}
			if callErr != nil && !retryCompactionProviderError(callErr) {
				return summary, sources, callErr
			}
			var next compactionSummary
			if callErr == nil {
				next, callErr = parseCompactionSummary(raw)
			}
			if callErr != nil {
				err = callErr
				if errors.Is(callErr, context.Canceled) {
					break
				}
				inputBudget = min(inputBudget/2, c.cfg.SummaryRetryInputTokens)
				continue
			}
			pageID := max(uint64(1), summary.NextSummaryPageID)
			summary.NextSummaryPageID = pageID + 1
			ordRange := pageOrdRange(page.Parts)
			next = stampSummaryPage(next, ordRange, pageID)
			next.SourceContext = sourceref.ForResponseWithAreas(page.Messages, raw, info.SessionAreas, info.AreasForSession)
			summary = appendSummaryPage(summary, next)
			recordAcceptedPageParts(sources, page.Parts, pageID, evictedRow)
			for i, lost := range reconcileSourceDispositions(sources, summary) {
				if lost {
					evictedRow[i] = true
				}
			}
			cursor = page.NextCursor
			accepted, err = true, nil
			break
		}
		if !accepted {
			break
		}
	}
	if cursor.rowIndex < len(rows) && err == nil {
		err = fmt.Errorf("summary work budget exhausted; remaining sources are referenced")
	}
	return summary, sources, err
}

// synthesisPrefix offers the prior record's referenced sources, oldest first,
// ahead of the rows this pass removed, so a bounded pass closes gaps first.
func synthesisPrefix(ctx context.Context, info SessionInfo, removed []ContextMessage) ([]ContextMessage, error) {
	if info.PriorContinuation == nil || info.ReadSource == nil {
		return removed, nil
	}
	offered := make(map[string]bool, len(removed))
	for _, row := range removed {
		offered[row.ID] = true
	}
	var pending []messageview.ContinuationSource
	for _, source := range info.PriorContinuation.Sources {
		if source.Disposition == messageview.ContinuationSourceReference && !offered[source.MessageID] {
			pending = append(pending, source)
		}
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Ord < pending[j].Ord })
	var rows []api.Message
	for _, source := range pending {
		row, ok, err := info.ReadSource(ctx, source.MessageID)
		if err != nil {
			return nil, err
		}
		if ok {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return removed, nil
	}
	return append(ContextMessagesFromAPI(api.DropDerivedMidTurnNotes(rows)), removed...), nil
}

// summarizedThrough returns the highest ordinal covered by a retained summary
// source. Under newest-first retention an evicted oldest page becomes
// reference-only without rolling back progress; earlier unprocessed or failed
// reference gaps remain re-offerable via synthesisPrefix and are checked
// separately so they can still advance and persist.
func summarizedThrough(sources []messageview.ContinuationSource) int64 {
	var through int64
	for _, source := range sources {
		if source.Disposition != messageview.ContinuationSourceReference && source.Ord > through {
			through = source.Ord
		}
	}
	return through
}

// hasUnclosedReferenceGap reports whether any reference-only source represents
// an unprocessed or failed gap rather than an oldest page evicted under
// newest-first retention.
func hasUnclosedReferenceGap(sources []messageview.ContinuationSource, evicted []bool, offered map[string]messageview.ContinuationSource) bool {
	var minRetained int64
	for _, source := range sources {
		if source.Disposition != messageview.ContinuationSourceReference {
			if minRetained == 0 || source.Ord < minRetained {
				minRetained = source.Ord
			}
		}
	}
	for i, source := range sources {
		if source.Disposition != messageview.ContinuationSourceReference {
			continue
		}
		if i < len(evicted) && evicted[i] {
			continue
		}
		if minRetained == 0 || source.Ord >= minRetained {
			return true
		}
		if offered != nil {
			if _, wasOffered := offered[source.MessageID]; wasOffered {
				return true
			}
		}
	}
	return false
}

func pageOrdRange(parts []summaryPagePart) summaryOrdRange {
	if len(parts) == 0 {
		return summaryOrdRange{}
	}
	ordRange := summaryOrdRange{startOrd: parts[0].Ord, endOrd: parts[0].Ord}
	for _, part := range parts[1:] {
		ordRange.startOrd = min(ordRange.startOrd, part.Ord)
		ordRange.endOrd = max(ordRange.endOrd, part.Ord)
	}
	return ordRange
}

func recordAcceptedPageParts(sources []messageview.ContinuationSource, parts []summaryPagePart, pageID uint64, evictedRow []bool) {
	for _, part := range parts {
		if part.RowIndex < 0 || part.RowIndex >= len(sources) {
			continue
		}
		src := &sources[part.RowIndex]
		if !slices.Contains(src.SummaryPages, pageID) {
			src.SummaryPages = append(src.SummaryPages, pageID)
		}
		if !part.More && !evictedRow[part.RowIndex] {
			src.SummaryComplete = true
		}
	}
}

func prepareContinuationSources(prefix []ContextMessage) ([]messageview.ContinuationSource, []summarySourceRow, error) {
	var sources []messageview.ContinuationSource
	var rows []summarySourceRow
	var sourceErr error
	commands := recordedCommandText(prefix)
	for _, row := range prefix {
		if row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts) {
			continue
		}
		prepared, err := newSummarySourceRow(row)
		sourceErr = errors.Join(sourceErr, err)
		tool := row.ToolName
		if tool == "" && len(row.ToolCalls) == 1 {
			tool = row.ToolCalls[0].Name
		}
		source := messageview.ContinuationSource{
			MessageID:   row.ID,
			Ord:         row.Ord,
			Tool:        tool,
			Handles:     append([]string(nil), row.EvidenceHandles...),
			Disposition: messageview.ContinuationSourceReference,
			Tokens:      tokenest.EstimateDefault(prepared.payload),
			Execution:   row.Execution,
			Conclusion:  row.CompletionOpening,
		}
		if toolcontract.IsClass(row.ToolName, toolcontract.ClassProgramExecution) {
			source.Command = commands[row.ToolCallID]
		}
		sources = append(sources, source)
		rows = append(rows, prepared)
	}
	return sources, rows, sourceErr
}

func nextSummaryPageID(record *messageview.Continuation) uint64 {
	next := uint64(1)
	if record == nil {
		return next
	}
	next = max(next, record.NextSummaryPageID)
	for _, list := range [][]messageview.ContinuationSummaryItem{record.Summary.Facts, record.Summary.Completed, record.Summary.Reacquire} {
		for _, item := range list {
			next = max(next, item.PageID+1)
		}
	}
	for _, src := range record.Sources {
		for _, id := range src.SummaryPages {
			next = max(next, id+1)
		}
	}
	return next
}

func priorSummary(record *messageview.Continuation) compactionSummary {
	if record == nil {
		return compactionSummary{NextSummaryPageID: 1}
	}
	return compactionSummary{
		NextSummaryPageID: nextSummaryPageID(record),
		Facts:             record.Summary.Facts,
		Completed:         record.Summary.Completed,
		Reacquire:         record.Summary.Reacquire,
	}
}

func summaryRecord(summary compactionSummary) messageview.ContinuationSummary {
	return messageview.ContinuationSummary{Facts: summary.Facts, Completed: summary.Completed, Reacquire: summary.Reacquire}
}
