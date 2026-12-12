package compaction

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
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
	var acceptedPages []acceptedSummaryPage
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
			ordRange := pageOrdRange(page.Parts)
			next = stampSummaryRange(next, ordRange)
			next.SourceContext = sourceref.ForResponse(page.Messages, raw)
			summary = appendSummaryPage(summary, next)
			acceptedPages = append(acceptedPages, acceptedSummaryPage{ordRange: ordRange, parts: page.Parts})
			recomputeAcceptedSourceDispositions(sources, acceptedPages, summary)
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

type acceptedSummaryPage struct {
	ordRange summaryOrdRange
	parts    []summaryPagePart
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

func recomputeAcceptedSourceDispositions(sources []messageview.ContinuationSource, pages []acceptedSummaryPage, summary compactionSummary) {
	surviving := survivingSummaryRanges(summary)
	anySurviving := make([]bool, len(sources))
	anyEvicted := make([]bool, len(sources))
	lastMore := make([]bool, len(sources))
	for _, page := range pages {
		_, pageSurvives := surviving[page.ordRange]
		for _, part := range page.parts {
			if part.RowIndex < 0 || part.RowIndex >= len(sources) {
				continue
			}
			lastMore[part.RowIndex] = part.More
			if pageSurvives {
				anySurviving[part.RowIndex] = true
			} else {
				anyEvicted[part.RowIndex] = true
			}
		}
	}
	for i := range sources {
		switch {
		case !anySurviving[i]:
			sources[i].Disposition = "reference"
		case anyEvicted[i] || lastMore[i]:
			sources[i].Disposition = "partial_summary_and_reference"
		default:
			sources[i].Disposition = "summary_and_reference"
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
			Disposition: "reference",
			Tokens:      tokenest.EstimateDefault(prepared.payload),
			Execution:   row.Execution,
			Conclusion:  row.CompletionOpening,
		}
		if row.ToolName == "command" {
			source.Command = commands[row.ToolCallID]
		}
		sources = append(sources, source)
		rows = append(rows, prepared)
	}
	return sources, rows, sourceErr
}

func priorSummary(record *messageview.Continuation) compactionSummary {
	if record == nil {
		return compactionSummary{}
	}
	return compactionSummary{Facts: record.Summary.Facts, Completed: record.Summary.Completed, Reacquire: record.Summary.Reacquire}
}

func summaryRecord(summary compactionSummary) messageview.ContinuationSummary {
	return messageview.ContinuationSummary{Facts: summary.Facts, Completed: summary.Completed, Reacquire: summary.Reacquire}
}
