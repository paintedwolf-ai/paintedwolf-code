package compaction

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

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
			if !source.IsPendingReference() {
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
			if !source.IsPendingReference() || offered[source.MessageID] || eligibleIDs[source.MessageID] {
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
	if info.ReadSource == nil {
		return prefixScanResult{prefix: removed, gap: prefixGapState{unreadGapOrd: unreadGapOrd}}, nil
	}
	var pending []messageview.ContinuationSource
	for _, source := range prior.Sources {
		if source.IsPendingReference() && !offered[source.MessageID] {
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
		if source.IsPendingReference() {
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
