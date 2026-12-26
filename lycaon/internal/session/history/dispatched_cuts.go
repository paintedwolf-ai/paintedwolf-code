package history

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// summarySnapshot captures the identity and content digest of one compaction
// summary present in a dispatched request.
type summarySnapshot struct {
	sourceID string
	digest   [sha256.Size]byte
}

func snapshotSummaries(rows []api.Message) []summarySnapshot {
	var out []summarySnapshot
	for _, row := range rows {
		if !messageview.IsCompactionSummary(row.ContentParts) || strings.TrimSpace(row.ID) == "" {
			continue
		}
		digest, _ := fittedMessageDigest(row)
		out = append(out, summarySnapshot{
			sourceID: "history:summary:" + strings.TrimSpace(row.ID),
			digest:   digest,
		})
	}
	return out
}

// requestBuild carries the exact view, cutoffs, and canonical input rows from
// which one fitted request was constructed.
type requestBuild struct {
	view            *store.CompactionView
	key             cutoffKey
	authority       string
	tail            cutoffMark
	work            cutoffMark
	fit             cutoffMark
	bodies          int64
	tailDim         string
	workDim         string
	canonicalSource []api.Message
}

// dispatchedCutState records the exact view, cutoffs, rendered summaries,
// coverage notices, and canonical row digests of the last dispatched request.
type dispatchedCutState struct {
	key             cutoffKey
	authority       string
	coveredOrd      int64
	coveredID       string
	tail            cutoffMark
	work            cutoffMark
	fit             cutoffMark
	bodies          int64
	tailDim         string
	workDim         string
	notices         []coverageNoticeSnapshot
	summaries       []summarySnapshot
	retainedDigests map[int64][sha256.Size]byte
	lastRetainedOrd int64
}

func buildDispatchedState(build requestBuild, fitted []api.Message) dispatchedCutState {
	cur := dispatchedCutState{
		key:       build.key,
		authority: build.authority,
		tail:      build.tail,
		work:      build.work,
		fit:       build.fit,
		bodies:    build.bodies,
		tailDim:   build.tailDim,
		workDim:   build.workDim,
		notices:   snapshotCoverageNotices(fitted),
		summaries: snapshotSummaries(fitted),
	}
	if build.view != nil {
		cur.coveredOrd = build.view.CoveredThroughOrd
		cur.coveredID = build.view.CoveredThroughID
	}
	fittedOrds := make(map[int64]bool, len(fitted))
	for _, row := range fitted {
		if row.Ord > 0 {
			fittedOrds[row.Ord] = true
		}
	}
	source := build.canonicalSource
	if len(source) == 0 {
		source = fitted
	}
	for _, row := range source {
		if row.Ord <= cur.coveredOrd || !fittedOrds[row.Ord] {
			continue
		}
		dig, err := CanonicalRowDigest(row)
		if err != nil {
			continue
		}
		if cur.retainedDigests == nil {
			cur.retainedDigests = make(map[int64][sha256.Size]byte, len(fittedOrds))
		}
		cur.retainedDigests[row.Ord] = dig
		if row.Ord > cur.lastRetainedOrd {
			cur.lastRetainedOrd = row.Ord
		}
	}
	return cur
}

// recordDispatched computes the HistoryCutFacts and scoped PromptChangeReceipts
// for a request from the view and cuts it was actually built with, compared
// directly against the last request dispatched for the session.
func (t *cutoffTracker) recordDispatched(
	sessionID string,
	build requestBuild,
	original, fitted []api.Message,
) (modelcall.HistoryCutFacts, []modelcall.PromptChangeReceipt) {
	cur := buildDispatchedState(build, fitted)
	fitOmissions := disjointOmissionIntervals(original, fitted)
	omissions := fittedOmissionIntervals(fitOmissions, cur.notices)

	t.mu.Lock()
	prev, hasPrev := t.dispatched.Load(sessionID)
	change, limitingDim, receipts := diffDispatched(prev, hasPrev, cur, fitOmissions, omissions, fitted)
	t.dispatched.Store(sessionID, cur)
	t.mu.Unlock()

	facts := modelcall.HistoryCutFacts{
		Generation:        cur.key.generation,
		CoveredThroughOrd: cur.coveredOrd,
		CoveredThroughID:  cur.coveredID,
		TailOrd:           cur.tail.ord,
		WorkingSetOrd:     cur.work.ord,
		FitOrd:            cur.fit.ord,
		BodiesOrd:         cur.bodies,
		Change:            change,
		LimitingDimension: limitingDim,
		Omissions:         omissions,
	}
	return facts, receipts
}

func diffDispatched(
	prev dispatchedCutState,
	hasPrev bool,
	cur dispatchedCutState,
	fitOmissions, omissions []modelcall.HistoryOmissionInterval,
	fitted []api.Message,
) (string, string, []modelcall.PromptChangeReceipt) {
	var receipts []modelcall.PromptChangeReceipt
	rev := fmt.Sprintf("gen:%d", cur.key.generation)
	change := ""
	limitingDim := ""
	note := func(reason, dim string) {
		if change == "" {
			change = reason
			limitingDim = dim
		} else if limitingDim == "" && dim != "" {
			limitingDim = dim
		}
	}

	if !hasPrev {
		hasState := cur.tail.ord > 0 || cur.work.ord > 0 || cur.fit.ord > 0 || cur.bodies > 0 ||
			cur.key.generation > 0 || len(cur.notices) > 0 || len(fitOmissions) > 0 || len(cur.summaries) > 0
		if hasState {
			dim := cur.workDim
			if cur.fit.ord > 0 || cur.bodies > 0 {
				dim = cutoffLimitTokens
			} else if dim == "" {
				dim = cur.tailDim
			}
			note(cutoffRebuilt, dim)
		}
		receipts = appendCutoffAdvanceReceipts(receipts, dispatchedCutState{}, cur, rev, note)
		receipts = appendCoverageNoticeReceipts(receipts, nil, cur.notices, fitOmissions, change, rev)
		if change == cutoffRebuilt {
			if maxOrd := maxCanonicalOrd(fitted); maxOrd > 0 {
				receipts = append(receipts, modelcall.PromptChangeReceipt{
					Kind:       modelcall.ReceiptStateRebuilt,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    1,
					OrdThrough: maxOrd,
					Reason:     cutoffRebuilt,
					Revision:   rev,
				})
			}
		}
		return change, limitingDim, receipts
	}

	switch {
	case cur.key.generation != prev.key.generation:
		if cur.coveredOrd > 0 {
			note(cutoffViewChanged, "")
			from := int64(1)
			if prev.coveredOrd > 0 && prev.coveredOrd < cur.coveredOrd {
				from = prev.coveredOrd + 1
			}
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptSummaryPublished,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: cur.coveredOrd,
				Reason:     cutoffViewChanged,
				Revision:   rev,
			})
		} else {
			note(cutoffLineageChanged, "")
			if prev.coveredOrd > 0 {
				receipts = append(receipts, modelcall.PromptChangeReceipt{
					Kind:       modelcall.ReceiptLineageChanged,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    1,
					OrdThrough: prev.coveredOrd,
					Reason:     "covered_source_changed",
					Revision:   rev,
				})
			}
		}
	case cur.coveredOrd != prev.coveredOrd || cur.coveredID != prev.coveredID:
		note(cutoffLineageChanged, "")
		if coveredEnd := max(prev.coveredOrd, cur.coveredOrd); coveredEnd > 0 {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptLineageChanged,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: coveredEnd,
				Reason:     "covered_watermark_changed",
				Revision:   rev,
			})
		}
	case cur.key != prev.key:
		note(cutoffConfigChanged, "")
		if maxOrd := maxCanonicalOrd(fitted); maxOrd > 0 {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptConfigChanged,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: maxOrd,
				Reason:     cutoffConfigChanged,
				Revision:   rev,
			})
		}
	case prev.authority != "" && cur.authority != "" && cur.authority != prev.authority:
		if maxOrd := maxCanonicalOrd(fitted); maxOrd > 0 {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptRecoveryChanged,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: maxOrd,
				Reason:     "rendering_authority_changed",
				Revision:   rev,
			})
		}
	}

	var summariesChanged bool
	receipts, summariesChanged = appendSummaryReceipts(receipts, prev.summaries, cur.summaries, change, rev)
	if summariesChanged {
		note(cutoffViewChanged, "")
	}

	receipts = appendCutoffAdvanceReceipts(receipts, prev, cur, rev, note)
	receipts = appendCoverageNoticeReceipts(receipts, prev.notices, cur.notices, fitOmissions, change, rev)

	if change != cutoffConfigChanged {
		if changedOrds := retainedMutationOrds(prev, cur, omissions); len(changedOrds) > 0 {
			note(cutoffLineageChanged, "")
			for _, r := range buildDisjointOrdinalReceipts(changedOrds, "retained_suffix_mutated") {
				r.Revision = rev
				receipts = append(receipts, r)
			}
		}
	}

	return change, limitingDim, receipts
}

func appendCutoffAdvanceReceipts(
	receipts []modelcall.PromptChangeReceipt,
	prev, cur dispatchedCutState,
	rev string,
	note func(reason, dim string),
) []modelcall.PromptChangeReceipt {
	if cur.bodies > prev.bodies {
		from := max(int64(1), prev.bodies+1)
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:       modelcall.ReceiptToolBodyProjected,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: cur.bodies,
			Reason:     cutoffFitAdvanced,
			Revision:   rev,
		})
		note(cutoffFitAdvanced, cutoffLimitTokens)
	}
	if cur.fit.ord > prev.fit.ord {
		from := max(int64(1), prev.fit.ord)
		through := cur.fit.ord - 1
		if through >= from {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptFitCutoffAdvanced,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: through,
				Reason:     cutoffFitAdvanced,
				Revision:   rev,
			})
		}
		note(cutoffFitAdvanced, cutoffLimitTokens)
	}
	if cur.work.ord > prev.work.ord {
		from := max(int64(1), prev.work.ord)
		through := cur.work.ord - 1
		if through >= from {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptWorkingSetAdvanced,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: through,
				Reason:     cutoffWorkAdvanced,
				Revision:   rev,
			})
		}
		note(cutoffWorkAdvanced, cur.workDim)
	}
	if cur.tail.ord > prev.tail.ord {
		from := max(int64(1), prev.tail.ord)
		through := cur.tail.ord - 1
		if through >= from {
			receipts = appendRangeReceiptsExcluding(
				receipts, from, through, cur.retainedDigests,
				modelcall.ReceiptTailCutoffAdvanced, cutoffTailAdvanced, rev,
			)
		}
		note(cutoffTailAdvanced, cur.tailDim)
	}
	return receipts
}

// appendRangeReceiptsExcluding appends disjoint receipts covering [from..through]
// while skipping any ordinal still retained in the current request (such as a
// preserved user intent row inside an evicted tail range).
func appendRangeReceiptsExcluding(
	receipts []modelcall.PromptChangeReceipt,
	from, through int64,
	retained map[int64][sha256.Size]byte,
	kind modelcall.PromptChangeReceiptKind,
	reason, rev string,
) []modelcall.PromptChangeReceipt {
	var excluded []int64
	for ord := range retained {
		if ord >= from && ord <= through {
			excluded = append(excluded, ord)
		}
	}
	slices.Sort(excluded)
	curStart := from
	for _, ord := range excluded {
		if ord > curStart {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       kind,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    curStart,
				OrdThrough: ord - 1,
				Reason:     reason,
				Revision:   rev,
			})
		}
		curStart = ord + 1
	}
	if curStart <= through {
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:       kind,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    curStart,
			OrdThrough: through,
			Reason:     reason,
			Revision:   rev,
		})
	}
	return receipts
}

// appendSummaryReceipts emits a scoped ReceiptSummaryPublished for every
// compaction summary that was replaced, removed, newly introduced, or changed
// content digest between two dispatched requests.
func appendSummaryReceipts(
	receipts []modelcall.PromptChangeReceipt,
	prev, cur []summarySnapshot,
	change, rev string,
) ([]modelcall.PromptChangeReceipt, bool) {
	reason := change
	if reason == "" {
		reason = cutoffViewChanged
	}
	prevByID := make(map[string]summarySnapshot, len(prev))
	for _, s := range prev {
		prevByID[s.sourceID] = s
	}
	curByID := make(map[string]summarySnapshot, len(cur))
	var changedIDs []string
	for _, s := range cur {
		curByID[s.sourceID] = s
		if prior, existed := prevByID[s.sourceID]; !existed || prior != s {
			changedIDs = append(changedIDs, s.sourceID)
		}
	}
	for _, p := range prev {
		if _, stillPresent := curByID[p.sourceID]; !stillPresent {
			changedIDs = append(changedIDs, p.sourceID)
		}
	}
	for _, sid := range changedIDs {
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:     modelcall.ReceiptSummaryPublished,
			Tier:     modelcall.PromptSourceTierHistory,
			SourceID: sid,
			Reason:   reason,
			Revision: rev,
		})
	}
	return receipts, len(changedIDs) > 0
}

func ordInOmissionIntervals(ord int64, intervals []modelcall.HistoryOmissionInterval) bool {
	for _, iv := range intervals {
		if iv.From <= ord && ord <= iv.Through {
			return true
		}
	}
	return false
}

func ordInNoticeSnapshots(ord int64, notices []coverageNoticeSnapshot) bool {
	for _, n := range notices {
		if n.from > 0 && n.from <= ord && ord <= n.through {
			return true
		}
	}
	return false
}

func retainedMutationOrds(
	prev, cur dispatchedCutState,
	omissions []modelcall.HistoryOmissionInterval,
) []int64 {
	var changed []int64
	accountedCut := func(ord int64) bool {
		return ord <= cur.coveredOrd ||
			(cur.tail.ord > 0 && ord < cur.tail.ord) ||
			(cur.work.ord > 0 && ord < cur.work.ord) ||
			(cur.fit.ord > 0 && ord < cur.fit.ord) ||
			ordInOmissionIntervals(ord, omissions)
	}
	for ord, prevDig := range prev.retainedDigests {
		if ord <= cur.coveredOrd {
			continue
		}
		if curDig, ok := cur.retainedDigests[ord]; ok {
			if curDig != prevDig {
				changed = append(changed, ord)
			}
			continue
		}
		if !accountedCut(ord) {
			changed = append(changed, ord)
		}
	}
	for ord := range cur.retainedDigests {
		if ord <= prev.coveredOrd || ord > prev.lastRetainedOrd {
			continue
		}
		if _, existed := prev.retainedDigests[ord]; existed {
			continue
		}
		prevCut := (prev.tail.ord > 0 && ord < prev.tail.ord) ||
			(prev.work.ord > 0 && ord < prev.work.ord) ||
			(prev.fit.ord > 0 && ord < prev.fit.ord) ||
			ordInNoticeSnapshots(ord, prev.notices)
		if !prevCut {
			changed = append(changed, ord)
		}
	}
	return changed
}
