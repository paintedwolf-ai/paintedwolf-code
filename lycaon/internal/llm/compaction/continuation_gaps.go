package compaction

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

type prefixGapState struct {
	unreadGapOrd      int64
	scannedThroughOrd int64
}

type prefixScanResult struct {
	prefix   []ContextMessage
	terminal []messageview.ContinuationSource
	gap      prefixGapState
}

// Offer pending sources oldest first, before newly removed rows.
func prepareSynthesisPrefix(ctx context.Context, info SessionInfo, removed []ContextMessage, cfg CompactionConfig) (prefixScanResult, error) {
	if info.PriorContinuation == nil {
		return prefixScanResult{prefix: removed}, nil
	}
	offered := make(map[string]bool, len(removed))
	for _, row := range removed {
		offered[row.ID] = true
	}
	prior := info.PriorContinuation
	if prior.UnsummarizedGapOrd > 0 && info.ReadSourcesAfter != nil {
		return scanOmittedSources(ctx, info, removed, offered, cfg)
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
		if !api.IsPromptHistoryMessage(row) || row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts) {
			source.Disposition = messageview.ContinuationSourceExcluded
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

// Record raw presence before prompt filtering to distinguish exclusions from deletions.
func scanOmittedSources(ctx context.Context, info SessionInfo, removed []ContextMessage, offered map[string]bool, cfg CompactionConfig) (prefixScanResult, error) {
	prior := info.PriorContinuation
	afterOrd := min(prior.SummaryThroughOrd, prior.UnsummarizedGapOrd-1)
	cursor := afterOrd
	accepted := priorSummary(prior)
	listed := make(map[string]bool, len(prior.Sources))
	summarized := make(map[string]bool, len(prior.Sources))
	for _, source := range prior.Sources {
		listed[source.MessageID] = true
		if !source.IsPendingReference() {
			summarized[source.MessageID] = true
		}
	}
	presentIDs := make(map[string]bool)
	eligibleIDs := make(map[string]bool)
	var rows []api.Message
	var unreadOrd int64
	var scannedThrough int64
	// Bound raw page reads by the same per-pass budget as summary work.
	budget := max(1, cfg.ChunkMaxPerPass)
	scanLimit := max(cfg.MessageSlice, cfg.MaxContinuationSources)
	for budget > 0 {
		page, nextUnread, reads, err := readGapPage(ctx, info, cursor, scanLimit, budget)
		if err != nil {
			return prefixScanResult{gap: prefixGapState{unreadGapOrd: prior.UnsummarizedGapOrd}}, err
		}
		budget -= reads
		unreadOrd = nextUnread
		for _, raw := range page {
			presentIDs[raw.ID] = true
		}
		filtered := api.FilterSummaryHistory(page)
		for _, row := range filtered {
			// A source the list no longer names is still read when its page survives.
			read := summarized[row.ID] || !listed[row.ID] && ordCoveredBySummary(row.Ord, accepted)
			if offered[row.ID] || read || row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts) {
				continue
			}
			eligibleIDs[row.ID] = true
			rows = append(rows, row)
		}
		if len(rows) >= scanLimit && nextUnread > 0 {
			break
		}
		if len(page) > 0 {
			cursor = page[len(page)-1].Ord
			if len(rows) == 0 {
				scannedThrough = max(scannedThrough, cursor)
			}
		}
		if nextUnread == 0 {
			if len(rows) == 0 {
				scannedThrough = max(scannedThrough, prior.ThroughOrd)
			}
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
		sort.SliceStable(prefix, func(i, j int) bool { return prefix[i].Ord < prefix[j].Ord })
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

// Defer a split tool group, or extend a page that starts with one.
func readGapPage(ctx context.Context, info SessionInfo, cursor int64, limit, budget int) ([]api.Message, int64, int, error) {
	var page []api.Message
	for reads := 1; ; reads++ {
		more, next, err := info.ReadSourcesAfter(ctx, cursor, info.PriorContinuation.ThroughOrd, limit)
		if err != nil {
			return nil, 0, reads, err
		}
		page = append(page, more...)
		if next == 0 || len(more) == 0 {
			return page, next, reads, nil
		}
		cut := openToolGroupCut(page)
		if cut == len(page) {
			return page, next, reads, nil
		}
		if cut > 0 {
			return page[:cut], page[cut].Ord, reads, nil
		}
		if reads == budget {
			return page, next, reads, nil
		}
		cursor = page[len(page)-1].Ord
	}
}

// A trailing unanswered call can still have results on the next page.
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

// Preserve prior coverage only below the first unresolved gap.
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
