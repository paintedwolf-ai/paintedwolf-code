package history

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// compactionReader owns reading a validated compaction view, its matching
// staged enrichment, and a bounded compaction input page from transcript and
// compaction storage.
type compactionReader struct {
	transcript Transcript
	compaction Compaction
}

func (r compactionReader) currentViewOnly(ctx context.Context, sess *api.Session) (*store.CompactionView, bool, error) {
	view, ok, err := r.compaction.GetCompactionView(ctx, sess.ID)
	if err != nil || !ok || view == nil || view.Generation != sess.CompactionGeneration {
		return nil, false, err
	}
	current, err := r.compaction.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err != nil || !current {
		return nil, false, err
	}
	return view, true, nil
}

// currentView returns the active view when its generation matches sess and its
// covered source range is current, along with any matching valid staged
// enrichment that strictly advances its continuation.
func (r compactionReader) currentView(ctx context.Context, sess *api.Session) (*store.CompactionView, *store.PendingCompactionEnrichment, bool, error) {
	view, ok, err := r.currentViewOnly(ctx, sess)
	if err != nil || !ok {
		return nil, nil, false, err
	}
	pending, staged, err := r.matchingPendingEnrichment(ctx, sess.ID, view)
	if err != nil {
		return nil, nil, false, err
	}
	if !staged {
		pending = nil
	}
	return view, pending, true, nil
}

func (r compactionReader) matchingPendingEnrichment(ctx context.Context, sessionID string, view *store.CompactionView) (*store.PendingCompactionEnrichment, bool, error) {
	if view == nil || view.Continuation == nil {
		return nil, false, nil
	}
	pending, staged, err := r.compaction.GetPendingCompactionEnrichment(ctx, sessionID)
	if err != nil || !staged || pending == nil || pending.Corrupt || pending.Continuation == nil {
		return nil, false, err
	}
	if pending.SourceGeneration != view.Generation ||
		pending.CoveredThroughOrd != view.CoveredThroughOrd ||
		pending.CoveredThroughID != view.CoveredThroughID ||
		pending.SourceSeq != view.SourceSeq ||
		pending.Continuation.ThroughOrd != view.Continuation.ThroughOrd ||
		!continuationAdvanced(view.Continuation, pending.Continuation) ||
		!hasCompactionSummaryMessage(pending.Messages) {
		return nil, false, nil
	}
	return pending, true, nil
}

func (r compactionReader) loadPage(ctx context.Context, sess *api.Session, cfg compaction.CompactionConfig, includeCoveredBase bool) ([]api.Message, int64, string, int64, bool, error) {
	var base []api.Message
	var coveredThroughOrd int64
	var coveredThroughID string
	var viewCheckOrd, viewCheckSeq int64
	var viewCheckID string
	repaired := false
	view, ok, err := r.currentViewOnly(ctx, sess)
	if err != nil {
		return nil, 0, "", 0, false, err
	}
	if ok {
		effective := viewEffectiveCoveredThrough(view, nil)
		if effective > 0 && effective < view.CoveredThroughOrd {
			for _, msg := range view.Messages {
				if msg.Ord <= 0 || msg.Ord <= effective {
					base = append(base, msg)
				}
			}
			coveredThroughOrd = effective
			viewCheckOrd = view.CoveredThroughOrd
			viewCheckID = view.CoveredThroughID
			viewCheckSeq = view.SourceSeq
			repaired = true
		} else if effective > 0 && effective == view.CoveredThroughOrd {
			base = append(base, view.Messages...)
			coveredThroughOrd = view.CoveredThroughOrd
			coveredThroughID = view.CoveredThroughID
			viewCheckOrd = view.CoveredThroughOrd
			viewCheckID = view.CoveredThroughID
			viewCheckSeq = view.SourceSeq
		}
	}
	bounds := canonicalTailBounds(cfg)
	var suffixClockBefore int64
	if r.compaction != nil {
		suffixClockBefore, err = r.compaction.TranscriptSeq(ctx, sess.ID)
		if err != nil {
			return nil, 0, "", 0, false, err
		}
	}
	suffix, hasMore, err := r.readBoundedSuffix(ctx, sess.ID, coveredThroughOrd, bounds)
	if err != nil {
		return nil, 0, "", 0, false, err
	}
	if repairOrd, needRepair := orphanToolRepairOrd(base, suffix); needRepair {
		trimmedBase := make([]api.Message, 0, len(base))
		for _, msg := range base {
			if msg.Ord <= 0 || msg.Ord <= repairOrd {
				trimmedBase = append(trimmedBase, msg)
			}
		}
		base = trimmedBase
		coveredThroughOrd = repairOrd
		coveredThroughID = ""
		repaired = true
		if r.compaction != nil {
			suffixClockBefore, err = r.compaction.TranscriptSeq(ctx, sess.ID)
			if err != nil {
				return nil, 0, "", 0, false, err
			}
		}
		suffix, hasMore, err = r.readBoundedSuffix(ctx, sess.ID, coveredThroughOrd, bounds)
		if err != nil {
			return nil, 0, "", 0, false, err
		}
	}
	trimmed := false
	for {
		var trimmedUnsettled, trimmedIncomplete bool
		suffix, trimmedUnsettled = trimUnsettledCompactionSuffix(suffix)
		if trimmedUnsettled {
			hasMore = false
			trimmed = true
		}
		suffix, trimmedIncomplete = trimIncompleteCompactionSuffix(suffix)
		if trimmedIncomplete {
			trimmed = true
		}
		if !trimmedUnsettled && !trimmedIncomplete {
			break
		}
	}
	if missing := firstGroupUnansweredCalls(suffix); len(missing) > 0 {
		preCompleteLast := suffix[len(suffix)-1]
		var stillInFlight bool
		suffix, hasMore, stillInFlight, err = completeFirstToolGroup(ctx, r.transcript, sess.ID, suffix, missing, hasMore, bounds)
		if err != nil {
			return nil, 0, "", 0, false, err
		}
		if stillInFlight {
			return nil, 0, "", 0, false, nil
		}
		if r.compaction != nil && preCompleteLast.Ord > 0 {
			// Recheck rows read before completeFirstToolGroup so edits made
			// while reading forward to close the first tool group cannot mix
			// two transcript states into one compaction page.
			stable, err := r.compaction.CompactionPrefixStable(ctx, sess.ID, preCompleteLast.Ord, preCompleteLast.ID, suffixClockBefore)
			if err != nil {
				return nil, 0, "", 0, false, err
			}
			if !stable {
				return nil, 0, "", 0, false, fmt.Errorf("compaction source changed while reading history")
			}
		}
	}
	if len(suffix) == 0 && len(base) > 0 {
		if !includeCoveredBase || trimmed || repaired {
			return nil, 0, "", 0, false, nil
		}
	}
	if len(base) > 0 {
		// Recheck after reading the suffix: its newer rows would otherwise mask
		// an edit to the compacted prefix made in between.
		current, err := r.compaction.CompactionViewCurrent(ctx, sess.ID, viewCheckOrd, viewCheckID, viewCheckSeq)
		if err != nil {
			return nil, 0, "", 0, false, err
		}
		if !current {
			return nil, 0, "", 0, false, fmt.Errorf("compaction source changed while reading history")
		}
	}
	// Edits to summarized rows still count after coverage repair.
	sourceSeq := viewCheckSeq
	for _, msg := range suffix {
		if msg.Ord > coveredThroughOrd {
			coveredThroughOrd = msg.Ord
			coveredThroughID = msg.ID
		}
		if msg.Seq > sourceSeq {
			sourceSeq = msg.Seq
		}
	}
	return append(base, suffix...), coveredThroughOrd, coveredThroughID, sourceSeq, hasMore, nil
}

func (r compactionReader) readBoundedSuffix(ctx context.Context, sessionID string, afterOrd int64, bounds tailWindowBounds) ([]api.Message, bool, error) {
	if bounds.maxRows <= 0 {
		bounds.maxRows = UncompactedLimit
	}
	var clockBefore int64
	if r.compaction != nil {
		seq, err := r.compaction.TranscriptSeq(ctx, sessionID)
		if err != nil {
			return nil, false, err
		}
		clockBefore = seq
	}
	var out []api.Message
	var usedTokens, usedBytes int
	cursor := afterOrd
	pages := 0
	var prevPageOrd int64
	var prevPageID string
	recheckEarlierPages := func() error {
		if pages <= 1 || prevPageOrd <= 0 || r.compaction == nil {
			return nil
		}
		stable, err := r.compaction.CompactionPrefixStable(ctx, sessionID, prevPageOrd, prevPageID, clockBefore)
		if err != nil {
			return err
		}
		if !stable {
			return fmt.Errorf("compaction source changed while reading history")
		}
		return nil
	}
	for len(out) < bounds.maxRows {
		if len(out) > 0 {
			last := out[len(out)-1]
			prevPageOrd = last.Ord
			prevPageID = last.ID
		}
		remaining := bounds.maxRows - len(out)
		pageLimit := min(UncompactedLimit, remaining) + 1
		page, err := r.transcript.ReadMessageWindow(ctx, sessionID, messageview.MessageWindow{
			After:    true,
			AfterOrd: cursor,
			Limit:    pageLimit,
		})
		if err != nil {
			return nil, false, err
		}
		pages++
		if len(page) == 0 {
			if err := recheckEarlierPages(); err != nil {
				return nil, false, err
			}
			return out, false, nil
		}
		for _, msg := range page {
			if len(out) >= bounds.maxRows {
				if err := recheckEarlierPages(); err != nil {
					return nil, false, err
				}
				return out, true, nil
			}
			msgTokens := estimateSingleMessageTokens(msg)
			msgBytes := estimateSingleMessageBytes(msg)
			if len(out) >= UncompactedLimit && ((bounds.maxTokens > 0 && usedTokens+msgTokens > bounds.maxTokens) || (bounds.maxBytes > 0 && usedBytes+msgBytes > bounds.maxBytes)) {
				if err := recheckEarlierPages(); err != nil {
					return nil, false, err
				}
				return out, true, nil
			}
			out = append(out, msg)
			usedTokens += msgTokens
			usedBytes += msgBytes
			cursor = msg.Ord
		}
		if len(page) < pageLimit {
			if err := recheckEarlierPages(); err != nil {
				return nil, false, err
			}
			return out, false, nil
		}
	}
	if err := recheckEarlierPages(); err != nil {
		return nil, false, err
	}
	return out, false, nil
}
