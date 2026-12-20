package compaction

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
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

const maxGapScanPages = 4

type prefixGapState struct {
	unreadGapOrd      int64
	scannedThroughOrd int64
}

type prefixScanResult struct {
	prefix   []ContextMessage
	terminal []messageview.ContinuationSource
	gap      prefixGapState
}

// summarizePrefix accounts for every source even when synthesis is unavailable.
// The returned prefixGapState records the lowest unread gap Ord (0 when sources
// covers every outstanding row) and any verified-empty/excluded prefix scanned.
func (c *SimpleCompactor) summarizePrefix(ctx context.Context, info SessionInfo, prefix []ContextMessage, beforeCall func(context.Context) error) (compactionSummary, []messageview.ContinuationSource, prefixGapState, error) {
	summary := priorSummary(info.PriorContinuation)
	scan, err := prepareSynthesisPrefix(ctx, info, prefix, max(c.cfg.MessageSlice, defaultMaxContinuationSources))
	if err != nil {
		return summary, nil, scan.gap, err
	}
	sources, segments, sourceErr := continuationSegments(scan.prefix, c.cfg.SummaryMessageTokens)
	combinedSources := func() []messageview.ContinuationSource {
		if len(scan.terminal) == 0 {
			return sources
		}
		return append(append([]messageview.ContinuationSource(nil), scan.terminal...), sources...)
	}
	if sourceErr != nil {
		return summary, combinedSources(), scan.gap, sourceErr
	}
	if len(segments) == 0 {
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
					return compactionSummary{}, nil, scan.gap, err
				}
			}
			calls++
			callCtx := WithSummaryFormat(ctx)
			raw, callErr := c.summary.Summarize(callCtx, system, input.Text, budget.Output)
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
	return summary, combinedSources(), scan.gap, err
}

// prepareSynthesisPrefix offers the prior record's referenced sources, oldest
// first, ahead of the rows this pass removed, so a bounded pass closes gaps
// first. When bounded source retention omitted earlier unsummarized rows, it
// recovers them from ReadSourcesAfter across bounded pages (recording raw
// presence before filtering so excluded rows are not conflated with deletion);
// if ReadSourcesAfter is unavailable, it preserves UnsummarizedGapOrd so
// coverage never advances across the gap.
func prepareSynthesisPrefix(ctx context.Context, info SessionInfo, removed []ContextMessage, scanLimit int) (prefixScanResult, error) {
	if info.PriorContinuation == nil {
		return prefixScanResult{prefix: removed}, nil
	}
	offered := make(map[string]bool, len(removed))
	for _, row := range removed {
		offered[row.ID] = true
	}
	prior := info.PriorContinuation
	if prior.UnsummarizedGapOrd > 0 && info.ReadSourcesAfter != nil {
		afterOrd := min(prior.SummaryThroughOrd, prior.UnsummarizedGapOrd-1)
		cursor := afterOrd
		summarized := make(map[string]bool, len(prior.Sources))
		for _, source := range prior.Sources {
			if !source.NeedsSynthesis() {
				summarized[source.MessageID] = true
			}
		}
		presentIDs := make(map[string]bool)
		eligibleIDs := make(map[string]bool)
		var rows []api.Message
		var unreadOrd int64
		var scannedThrough int64
		for pageNum := 0; pageNum < maxGapScanPages; pageNum++ {
			page, nextUnread, err := info.ReadSourcesAfter(ctx, cursor, prior.ThroughOrd, scanLimit)
			if err != nil {
				return prefixScanResult{gap: prefixGapState{unreadGapOrd: prior.UnsummarizedGapOrd}}, err
			}
			// Preserve open tool-call groups across raw page boundaries: if an
			// assistant tool-call row has an unanswered call within this page and
			// more canonical rows follow, defer it to the next page (or extend
			// within the bounded read budget when it starts at index 0).
			for nextUnread > 0 {
				cut := openToolGroupCut(page)
				if cut == len(page) {
					break
				}
				if cut > 0 {
					nextUnread = page[cut].Ord
					page = page[:cut]
					break
				}
				if pageNum+1 >= maxGapScanPages {
					break
				}
				pageNum++
				extCursor := page[len(page)-1].Ord
				more, moreUnread, extErr := info.ReadSourcesAfter(ctx, extCursor, prior.ThroughOrd, scanLimit)
				if extErr != nil {
					return prefixScanResult{gap: prefixGapState{unreadGapOrd: prior.UnsummarizedGapOrd}}, extErr
				}
				page = append(page, more...)
				nextUnread = moreUnread
				if len(more) == 0 {
					break
				}
			}
			unreadOrd = nextUnread
			for _, raw := range page {
				presentIDs[raw.ID] = true
			}
			filtered := api.DropDerivedMidTurnNotes(api.FilterPromptHistory(page))
			for _, row := range filtered {
				if offered[row.ID] || summarized[row.ID] || row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts) {
					continue
				}
				eligibleIDs[row.ID] = true
				rows = append(rows, row)
			}
			if len(rows) > 0 {
				break
			}
			if len(page) > 0 {
				scannedThrough = max(scannedThrough, page[len(page)-1].Ord)
				cursor = page[len(page)-1].Ord
			}
			if nextUnread == 0 {
				scannedThrough = max(scannedThrough, prior.ThroughOrd)
				break
			}
			if len(page) == 0 {
				break
			}
		}
		var terminal []messageview.ContinuationSource
		for _, source := range prior.Sources {
			if !source.NeedsSynthesis() || offered[source.MessageID] || eligibleIDs[source.MessageID] {
				continue
			}
			if source.Ord > afterOrd && (unreadOrd == 0 || source.Ord < unreadOrd) {
				if presentIDs[source.MessageID] {
					source.Disposition = messageview.ContinuationSourceExcluded
				} else {
					source.Disposition = messageview.ContinuationSourceDeleted
				}
				terminal = append(terminal, source)
			}
		}
		prefix := removed
		if len(rows) > 0 {
			prefix = append(ContextMessagesFromAPI(rows), removed...)
		}
		return prefixScanResult{
			prefix:   prefix,
			terminal: terminal,
			gap: prefixGapState{
				unreadGapOrd:      unreadOrd,
				scannedThroughOrd: scannedThrough,
			},
		}, nil
	}
	unreadGapOrd := prior.UnsummarizedGapOrd
	if unreadGapOrd > 0 && len(removed) > 0 {
		minOrd, maxOrd := removed[0].Ord, removed[0].Ord
		for _, row := range removed[1:] {
			minOrd = min(minOrd, row.Ord)
			maxOrd = max(maxOrd, row.Ord)
		}
		if minOrd <= unreadGapOrd && maxOrd >= prior.ThroughOrd {
			unreadGapOrd = 0
		}
	}
	if info.ReadSource == nil {
		return prefixScanResult{prefix: removed, gap: prefixGapState{unreadGapOrd: unreadGapOrd}}, nil
	}
	var pending []messageview.ContinuationSource
	for _, source := range prior.Sources {
		if source.NeedsSynthesis() && !offered[source.MessageID] {
			pending = append(pending, source)
		}
	}
	sort.SliceStable(pending, func(i, j int) bool { return continuationSourceLess(pending[i], pending[j]) })
	var rows []api.Message
	var terminal []messageview.ContinuationSource
	for _, source := range pending {
		row, ok, err := info.ReadSource(ctx, source.MessageID)
		if err != nil {
			return prefixScanResult{gap: prefixGapState{unreadGapOrd: unreadGapOrd}}, err
		}
		if !ok {
			source.Disposition = messageview.ContinuationSourceDeleted
			terminal = append(terminal, source)
			continue
		}
		rows = append(rows, row)
	}
	prefix := removed
	if len(rows) > 0 {
		prefix = append(ContextMessagesFromAPI(api.DropDerivedMidTurnNotes(rows)), removed...)
	}
	return prefixScanResult{
		prefix:   prefix,
		terminal: terminal,
		gap:      prefixGapState{unreadGapOrd: unreadGapOrd},
	}, nil
}

// openToolGroupCut returns the index of the trailing eligible assistant message
// whose tool-call group is still open at the end of page (unanswered and not
// closed by a subsequent eligible message), or len(page) when no tool-call
// group is open at the end of page.
func openToolGroupCut(page []api.Message) int {
	openIdx := -1
	var remaining map[string]struct{}
	for i, msg := range page {
		if !api.IsPromptHistoryMessage(msg) {
			continue
		}
		if msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			openIdx = -1
			remaining = nil
			pending := make(map[string]struct{}, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					pending[id] = struct{}{}
				}
			}
			if len(pending) > 0 {
				openIdx = i
				remaining = pending
			}
			continue
		}
		if openIdx < 0 {
			continue
		}
		if msg.Role == api.MessageRoleTool {
			if msg.ToolResult != nil {
				if id := strings.TrimSpace(msg.ToolResult.ToolCallID); id != "" {
					delete(remaining, id)
					if len(remaining) == 0 {
						openIdx = -1
						remaining = nil
					}
				}
			}
			continue
		}
		if api.IsInternalHostUserNudge(msg) || api.IsAgentNoteMessage(msg) {
			continue
		}
		openIdx = -1
		remaining = nil
	}
	if openIdx < 0 {
		return len(page)
	}
	return openIdx
}

// summarizedThrough ends at the last source of the unbroken summarized run from
// the record's start, so neither a referenced gap nor an omitted unsummarized
// gap is ever reported as covered. Prior coverage below the oldest gap is
// preserved when bounded source retention no longer holds earlier summarized rows.
func summarizedThrough(priorThrough, gapOrd int64, sources []messageview.ContinuationSource) int64 {
	ordered := append([]messageview.ContinuationSource(nil), sources...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Ord < ordered[j].Ord })
	var through int64
	gapAtOrBeforePrior := gapOrd > 0 && gapOrd <= priorThrough
	for _, source := range ordered {
		if gapOrd > 0 && source.Ord >= gapOrd {
			break
		}
		if source.NeedsSynthesis() {
			if source.Ord <= priorThrough {
				gapAtOrBeforePrior = true
			}
			break
		}
		through = max(through, source.Ord)
	}
	if !gapAtOrBeforePrior && priorThrough > through {
		return priorThrough
	}
	return through
}

func acceptSummarySegments(sources []messageview.ContinuationSource, remaining map[string]int, accepted []ContextMessage) {
	for _, segment := range accepted {
		remaining[segment.ID]--
		disposition := messageview.ContinuationSourcePartialSummary
		if remaining[segment.ID] == 0 {
			disposition = messageview.ContinuationSourceSummary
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
			Disposition: messageview.ContinuationSourceReference, Tokens: tokenest.EstimateDefault(content), Execution: row.Execution, Conclusion: row.CompletionOpening}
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
