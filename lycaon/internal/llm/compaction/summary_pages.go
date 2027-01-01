package compaction

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
// The returned prefixGapState records the lowest unread gap Ord (0 when sources
// covers every outstanding row) and any verified-empty/excluded prefix scanned.
func (c *SimpleCompactor) summarizePrefix(ctx context.Context, info SessionInfo, prefix []ContextMessage, beforeCall func(context.Context) error) (compactionSummary, []messageview.ContinuationSource, prefixGapState, error) {
	summary := priorSummary(info.PriorContinuation)
	scan, err := prepareSynthesisPrefix(ctx, info, prefix, c.cfg)
	if err != nil {
		return summary, nil, scan.gap, err
	}
	sources, rows, sourceErr := prepareContinuationSources(scan.prefix)
	combinedSources := func() []messageview.ContinuationSource {
		if len(scan.terminal) == 0 {
			return sources
		}
		return append(append([]messageview.ContinuationSource(nil), scan.terminal...), sources...)
	}
	if sourceErr != nil {
		return summary, combinedSources(), scan.gap, sourceErr
	}
	if gap := scan.gap.unreadGapOrd; gap > 0 {
		// Rows beyond an unread gap wait for it, so accepted coverage stays one
		// unbroken range and no later read offers them twice.
		if beyond := slices.IndexFunc(rows, func(row summarySourceRow) bool { return row.msg.Ord >= gap }); beyond >= 0 {
			rows = rows[:beyond]
		}
	}
	if len(rows) == 0 {
		return summary, combinedSources(), scan.gap, nil
	}
	if c.summary == nil {
		return summary, combinedSources(), scan.gap, fmt.Errorf("summarizer unavailable")
	}
	system, err := guidance.RenderCompactionSystemPrompt(ctx, guidance.CompactionSessionSummarySystemRef)
	if err != nil {
		return summary, combinedSources(), scan.gap, err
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
					return compactionSummary{}, nil, scan.gap, err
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
				return summary, combinedSources(), scan.gap, ctx.Err()
			}
			if callErr != nil && !retryCompactionProviderError(callErr) {
				return summary, combinedSources(), scan.gap, callErr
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
			summary = appendSummaryPage(summary, next, continuationSummaryTokens(c.cfg.ModelContextWindow))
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
	return summary, combinedSources(), scan.gap, err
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
