package compaction

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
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
	sources, segments, sourceErr := continuationSegments(prefix, c.cfg.SummaryMessageTokens)
	if sourceErr != nil {
		return summary, sources, sourceErr
	}
	if len(segments) == 0 {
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
	calls, position := 0, 0
	remaining := map[string]int{}
	for _, segment := range segments {
		remaining[segment.ID]++
	}
	for position < len(segments) && calls < c.cfg.ChunkMaxPerPass {
		info.PriorContinuation = &messageview.Continuation{Summary: summaryRecord(summary)}
		inputBudget := budget.Input
		accepted := false
		for attempt := 0; attempt < 2 && calls < c.cfg.ChunkMaxPerPass; attempt++ {
			input, buildErr := BuildCompactionInput(ctx, info, segments[position:], inputBudget, c.cfg.SummaryMessageTokens)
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
			raw, callErr := c.summary.Summarize(callCtx, system, input.Text, budget.Output)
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
			next.SourceContext = sourceref.ForResponse(input.Messages, raw)
			summary = appendSummaryPage(summary, next)
			acceptSummarySegments(sources, remaining, segments[position:position+input.Consumed])
			position += input.Consumed
			accepted, err = true, nil
			break
		}
		if !accepted {
			break
		}
	}
	if position < len(segments) && err == nil {
		err = fmt.Errorf("summary work budget exhausted; remaining sources are referenced")
	}
	return summary, sources, err
}

func acceptSummarySegments(sources []messageview.ContinuationSource, remaining map[string]int, accepted []ContextMessage) {
	for _, segment := range accepted {
		remaining[segment.ID]--
		disposition := "partial_summary_and_reference"
		if remaining[segment.ID] == 0 {
			disposition = "summary_and_reference"
		}
		for i := range sources {
			if sources[i].MessageID == segment.ID {
				sources[i].Disposition = disposition
			}
		}
	}
}

func continuationSegments(rows []ContextMessage, tokens int) ([]messageview.ContinuationSource, []ContextMessage, error) {
	var sources []messageview.ContinuationSource
	var segments []ContextMessage
	var sourceErr error
	commands := recordedCommandText(rows)
	width := max(1, tokens*tokenest.DefaultDivisor)
	for _, row := range rows {
		if row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts) {
			continue
		}
		content, err := sourceData(row)
		sourceErr = errors.Join(sourceErr, err)
		tool := row.ToolName
		if tool == "" && len(row.ToolCalls) == 1 {
			tool = row.ToolCalls[0].Name
		}
		source := messageview.ContinuationSource{MessageID: row.ID, Ord: row.Ord,
			Tool: tool, Handles: append([]string(nil), row.EvidenceHandles...),
			Disposition: "reference", Tokens: tokenest.EstimateDefault(content), Execution: row.Execution, Conclusion: row.CompletionOpening}
		if row.ToolName == "command" {
			source.Command = commands[row.ToolCallID]
		}
		sources = append(sources, source)
		runes := []rune(content)
		for start := 0; start < len(runes); start += width {
			segment := row
			segment.Content, err = summaryFragment(row, string(runes[start:min(start+width, len(runes))]), start/width+1, (len(runes)+width-1)/width)
			sourceErr = errors.Join(sourceErr, err)
			segment.ContentParts = nil
			segment.ToolCalls = nil
			segment.ToolName = tool
			segment.Authority = api.ContentAuthorityNone
			segments = append(segments, segment)
		}
	}
	return sources, segments, sourceErr
}

func priorSummary(record *messageview.Continuation) compactionSummary {
	if record == nil {
		return compactionSummary{}
	}
	return compactionSummary{Facts: record.Summary.Facts, Completed: record.Summary.Completed,
		Pending: record.Summary.Pending, Reacquire: record.Summary.Reacquire, Constraints: record.Summary.Constraints}
}

func summaryRecord(summary compactionSummary) messageview.ContinuationSummary {
	return messageview.ContinuationSummary{Facts: summary.Facts, Completed: summary.Completed,
		Pending: summary.Pending, Reacquire: summary.Reacquire, Constraints: summary.Constraints}
}
