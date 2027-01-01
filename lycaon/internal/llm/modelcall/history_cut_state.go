package modelcall

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
)

// History cutoff transition reasons and limiting dimensions.
const (
	HistoryCutChangeRebuilt        = "state_rebuilt"
	HistoryCutChangeViewChanged    = "view_changed"
	HistoryCutChangeConfigChanged  = "config_changed"
	HistoryCutChangeLineageChanged = "lineage_changed"
	HistoryCutChangeTailAdvanced   = "tail_advanced"
	HistoryCutChangeWorkAdvanced   = "working_set_advanced"
	HistoryCutChangeFitAdvanced    = "fit_advanced"
	HistoryCutLimitTokens          = "tokens"
)

// HistoryCutKey identifies the projection configuration under which one
// request's history cutoffs were computed.
type HistoryCutKey struct {
	Generation int
	Provider   string
	Model      string
	Window     int
	Hard       int
	Target     int
}

// HistorySummaryState captures the identity and content digest of one
// compaction summary present in a fitted request.
type HistorySummaryState struct {
	SourceID string
	Digest   [sha256.Size]byte
}

// HistoryCoverageNoticeState captures the identity, covered interval, and
// digest of one history coverage notice present in a fitted request.
type HistoryCoverageNoticeState struct {
	SourceID string
	From     int64
	Through  int64
	Digest   [sha256.Size]byte
}

// HistoryAnchoredState is a host text that stands after a history row, such as a
// skill's procedure after the tool results that loaded it.
type HistoryAnchoredState struct {
	SourceID string
	AfterOrd int64
	Digest   [sha256.Size]byte
}

// HistoryCutState carries the request-bound history view, cutoffs, summaries,
// coverage notices, and retained canonical digests for one fitted request.
// Adjacent succeeded dispatches are compared at telemetry/ledger time so a
// failed, canceled, or discarded plan never advances the baseline.
type HistoryCutState struct {
	Present                     bool
	AnchorsRebuilt              bool
	Key                         HistoryCutKey
	Authority                   string
	CoveredThroughOrd           int64
	CoveredThroughID            string
	TailOrd                     int64
	WorkingSetOrd               int64
	FitOrd                      int64
	BodiesOrd                   int64
	TailLimitingDimension       string
	WorkingSetLimitingDimension string
	FitOmissions                []HistoryOmissionInterval
	Omissions                   []HistoryOmissionInterval
	Notices                     []HistoryCoverageNoticeState
	Anchored                    []HistoryAnchoredState
	Summaries                   []HistorySummaryState
	ShortenedOrds               []int64
	RetainedDigests             map[int64][sha256.Size]byte
	// RetainedOrds lists those rows in the order the request sent them. A
	// settled answer can stand after rows with a higher ord.
	RetainedOrds    []int64
	LastRetainedOrd int64
	MaxCanonicalOrd int64
}

// Clone returns an independent copy of s suitable for request detachment and
// ledger baseline retention.
func (s HistoryCutState) Clone() HistoryCutState {
	out := s
	out.FitOmissions = slices.Clone(s.FitOmissions)
	out.Omissions = slices.Clone(s.Omissions)
	out.Notices = slices.Clone(s.Notices)
	out.Anchored = slices.Clone(s.Anchored)
	out.Summaries = slices.Clone(s.Summaries)
	out.ShortenedOrds = slices.Clone(s.ShortenedOrds)
	out.RetainedDigests = maps.Clone(s.RetainedDigests)
	out.RetainedOrds = slices.Clone(s.RetainedOrds)
	return out
}

// Facts returns the static HistoryCutFacts carried by this request without
// comparing against any prior dispatch.
func (s HistoryCutState) Facts() HistoryCutFacts {
	return HistoryCutFacts{
		Generation:        s.Key.Generation,
		CoveredThroughOrd: s.CoveredThroughOrd,
		CoveredThroughID:  s.CoveredThroughID,
		TailOrd:           s.TailOrd,
		WorkingSetOrd:     s.WorkingSetOrd,
		FitOrd:            s.FitOrd,
		BodiesOrd:         s.BodiesOrd,
		Omissions:         slices.Clone(s.Omissions),
	}
}

// HasActiveCuts reports whether this request carries any active compaction
// generation, cutoff, omission, coverage notice, or summary.
func (s HistoryCutState) HasActiveCuts() bool {
	return s.TailOrd > 0 || s.WorkingSetOrd > 0 || s.FitOrd > 0 || s.BodiesOrd > 0 ||
		s.Key.Generation > 0 || len(s.Notices) > 0 || len(s.FitOmissions) > 0 || len(s.Summaries) > 0
}

// TransitionReceipts computes the scoped history change receipts between
// previous (the last succeeded dispatch) and s.
func (s HistoryCutState) TransitionReceipts(previous HistoryCutState, hasPrevious bool) []PromptChangeReceipt {
	_, receipts := s.Transition(previous, hasPrevious)
	return receipts
}

// Transition computes the HistoryCutFacts (including Change and
// LimitingDimension) and scoped PromptChangeReceipts between previous (the last
// succeeded dispatch) and s. A discarded or failed plan never advances the
// baseline.
func (s HistoryCutState) Transition(previous HistoryCutState, hasPrevious bool) (HistoryCutFacts, []PromptChangeReceipt) {
	facts := s.Facts()
	if !s.Present {
		return facts, nil
	}
	change, limitingDim, receipts := diffHistoryCutState(previous, hasPrevious, s)
	facts.Change = change
	facts.LimitingDimension = limitingDim
	return facts, receipts
}

func diffHistoryCutState(
	prev HistoryCutState,
	hasPrev bool,
	cur HistoryCutState,
) (string, string, []PromptChangeReceipt) {
	rev := fmt.Sprintf("gen:%d", cur.Key.Generation)
	if !hasPrev {
		return diffColdHistoryCutState(cur, rev)
	}

	var receipts []PromptChangeReceipt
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

	if cur.AnchorsRebuilt && cur.HasActiveCuts() {
		note(HistoryCutChangeRebuilt, activeCutDimension(cur))
		if cur.MaxCanonicalOrd > 0 {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptStateRebuilt,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: cur.MaxCanonicalOrd,
				Reason:     HistoryCutChangeRebuilt,
				Revision:   rev,
			})
		}
	}

	var summaryCoveredFrom, summaryCoveredThrough int64
	receipts, summaryCoveredFrom, summaryCoveredThrough = appendStructuralHistoryReceipts(receipts, prev, cur, rev, note)

	var summariesChanged bool
	receipts, summariesChanged = appendSummaryReceipts(receipts, prev.Summaries, cur.Summaries, change, rev)
	if summariesChanged {
		note(HistoryCutChangeViewChanged, "")
	}

	receipts = appendCutoffAdvanceReceipts(receipts, prev, cur, rev, note)
	receipts = appendCoverageNoticeReceipts(receipts, prev.Notices, cur.Notices, cur.FitOmissions, change, rev)

	// When tool-body projection moves back, previously projected tool bodies
	// reappear in full form and need a scoped receipt.
	if cur.BodiesOrd < prev.BodiesOrd {
		from := max(int64(1), cur.BodiesOrd+1)
		receipts = append(receipts, PromptChangeReceipt{
			Kind:       ReceiptToolBodyProjected,
			Tier:       PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: prev.BodiesOrd,
			Reason:     HistoryCutChangeRebuilt,
			Revision:   rev,
		})
		note(HistoryCutChangeRebuilt, "")
	}

	if change != HistoryCutChangeConfigChanged {
		receipts = appendRetainedDiffReceipts(receipts, prev, cur, summaryCoveredFrom, summaryCoveredThrough, rev, note)
	}

	receipts = appendAnchorReceipts(receipts, prev.Anchored, cur.Anchored, change, rev)

	return change, limitingDim, receipts
}

func activeCutDimension(cur HistoryCutState) string {
	if cur.FitOrd > 0 || cur.BodiesOrd > 0 {
		return HistoryCutLimitTokens
	}
	if cur.WorkingSetLimitingDimension != "" {
		return cur.WorkingSetLimitingDimension
	}
	return cur.TailLimitingDimension
}

func diffColdHistoryCutState(cur HistoryCutState, rev string) (string, string, []PromptChangeReceipt) {
	var receipts []PromptChangeReceipt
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
	if cur.HasActiveCuts() {
		note(HistoryCutChangeRebuilt, activeCutDimension(cur))
	}
	receipts = appendCutoffAdvanceReceipts(receipts, HistoryCutState{}, cur, rev, note)
	receipts = appendCoverageNoticeReceipts(receipts, nil, cur.Notices, cur.FitOmissions, change, rev)
	if change == HistoryCutChangeRebuilt && cur.MaxCanonicalOrd > 0 {
		receipts = append(receipts, PromptChangeReceipt{
			Kind:       ReceiptStateRebuilt,
			Tier:       PromptSourceTierHistory,
			OrdFrom:    1,
			OrdThrough: cur.MaxCanonicalOrd,
			Reason:     HistoryCutChangeRebuilt,
			Revision:   rev,
		})
	}
	return change, limitingDim, receipts
}

func appendStructuralHistoryReceipts(
	receipts []PromptChangeReceipt,
	prev, cur HistoryCutState,
	rev string,
	note func(reason, dim string),
) ([]PromptChangeReceipt, int64, int64) {
	switch {
	case cur.Key.Generation != prev.Key.Generation:
		if cur.CoveredThroughOrd > 0 {
			note(HistoryCutChangeViewChanged, "")
			from := int64(1)
			if prev.CoveredThroughOrd > 0 && prev.CoveredThroughOrd < cur.CoveredThroughOrd {
				from = prev.CoveredThroughOrd + 1
			}
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptSummaryPublished,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: cur.CoveredThroughOrd,
				Reason:     HistoryCutChangeViewChanged,
				Revision:   rev,
			})
			return receipts, from, cur.CoveredThroughOrd
		}
		note(HistoryCutChangeLineageChanged, "")
		if prev.CoveredThroughOrd > 0 {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptLineageChanged,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: prev.CoveredThroughOrd,
				Reason:     "covered_source_changed",
				Revision:   rev,
			})
		}
	case cur.CoveredThroughOrd != prev.CoveredThroughOrd || cur.CoveredThroughID != prev.CoveredThroughID:
		note(HistoryCutChangeLineageChanged, "")
		if coveredEnd := max(prev.CoveredThroughOrd, cur.CoveredThroughOrd); coveredEnd > 0 {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptLineageChanged,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: coveredEnd,
				Reason:     "covered_watermark_changed",
				Revision:   rev,
			})
		}
	case cur.Key != prev.Key:
		note(HistoryCutChangeConfigChanged, "")
		if cur.MaxCanonicalOrd > 0 {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptConfigChanged,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: cur.MaxCanonicalOrd,
				Reason:     HistoryCutChangeConfigChanged,
				Revision:   rev,
			})
		}
	case prev.Authority != "" && cur.Authority != "" && cur.Authority != prev.Authority:
		if cur.MaxCanonicalOrd > 0 {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       ReceiptRecoveryChanged,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: cur.MaxCanonicalOrd,
				Reason:     "rendering_authority_changed",
				Revision:   rev,
			})
		}
	}
	return receipts, 0, 0
}

func appendRetainedDiffReceipts(
	receipts []PromptChangeReceipt,
	prev, cur HistoryCutState,
	summaryCoveredFrom, summaryCoveredThrough int64,
	rev string,
	note func(reason, dim string),
) []PromptChangeReceipt {
	changedOrds, reappearedOrds, newlyCoveredOrds := diffRetainedRows(prev, cur, summaryCoveredFrom, summaryCoveredThrough)
	if len(newlyCoveredOrds) > 0 {
		note(HistoryCutChangeViewChanged, "")
		for _, r := range buildDisjointReceipts(newlyCoveredOrds, ReceiptSummaryPublished, HistoryCutChangeViewChanged) {
			r.Revision = rev
			receipts = append(receipts, r)
		}
	}
	if len(reappearedOrds) > 0 {
		note(HistoryCutChangeRebuilt, "")
		for _, r := range buildDisjointReceipts(reappearedOrds, ReceiptStateRebuilt, HistoryCutChangeRebuilt) {
			r.Revision = rev
			receipts = append(receipts, r)
		}
	}
	if len(changedOrds) > 0 {
		note(HistoryCutChangeLineageChanged, "")
		for _, r := range buildDisjointReceipts(changedOrds, ReceiptLineageChanged, "retained_suffix_mutated") {
			r.Revision = rev
			receipts = append(receipts, r)
		}
	}
	return receipts
}

func appendCutoffAdvanceReceipts(
	receipts []PromptChangeReceipt,
	prev, cur HistoryCutState,
	rev string,
	note func(reason, dim string),
) []PromptChangeReceipt {
	newlyShortened := newlyShortenedOrds(prev.ShortenedOrds, cur.ShortenedOrds)
	if cur.BodiesOrd > prev.BodiesOrd {
		from := max(int64(1), prev.BodiesOrd+1)
		receipts = append(receipts, PromptChangeReceipt{
			Kind:       ReceiptToolBodyProjected,
			Tier:       PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: cur.BodiesOrd,
			Reason:     HistoryCutChangeFitAdvanced,
			Revision:   rev,
		})
		note(HistoryCutChangeFitAdvanced, HistoryCutLimitTokens)
	}
	if cur.FitOrd > prev.FitOrd {
		from := max(int64(1), prev.FitOrd)
		through := cur.FitOrd - 1
		if through >= from {
			receipts = appendRangeReceiptsExcluding(
				receipts, from, through, cur.RetainedDigests, newlyShortened,
				ReceiptFitCutoffAdvanced, HistoryCutChangeFitAdvanced, rev,
			)
		}
		note(HistoryCutChangeFitAdvanced, HistoryCutLimitTokens)
	}
	if cur.WorkingSetOrd > prev.WorkingSetOrd {
		from := max(int64(1), prev.WorkingSetOrd)
		through := cur.WorkingSetOrd - 1
		if through >= from {
			receipts = appendRangeReceiptsExcluding(
				receipts, from, through, cur.RetainedDigests, newlyShortened,
				ReceiptWorkingSetAdvanced, HistoryCutChangeWorkAdvanced, rev,
			)
		}
		note(HistoryCutChangeWorkAdvanced, cur.WorkingSetLimitingDimension)
	}
	if cur.TailOrd > prev.TailOrd {
		from := max(int64(1), prev.TailOrd)
		through := cur.TailOrd - 1
		if through >= from {
			receipts = appendRangeReceiptsExcluding(
				receipts, from, through, cur.RetainedDigests, newlyShortened,
				ReceiptTailCutoffAdvanced, HistoryCutChangeTailAdvanced, rev,
			)
		}
		note(HistoryCutChangeTailAdvanced, cur.TailLimitingDimension)
	}
	return receipts
}

func newlyShortenedOrds(prev, cur []int64) map[int64]bool {
	if len(cur) == 0 {
		return nil
	}
	var prevSet map[int64]bool
	if len(prev) > 0 {
		prevSet = make(map[int64]bool, len(prev))
		for _, ord := range prev {
			prevSet[ord] = true
		}
	}
	var out map[int64]bool
	for _, ord := range cur {
		if ord <= 0 || prevSet[ord] {
			continue
		}
		if out == nil {
			out = make(map[int64]bool)
		}
		out[ord] = true
	}
	return out
}

// appendRangeReceiptsExcluding appends disjoint receipts covering [from..through]
// while skipping any ordinal still retained in the current request (such as a
// preserved user intent row inside an evicted tail range), except ordinals that
// were newly shortened in place by this cut.
func appendRangeReceiptsExcluding(
	receipts []PromptChangeReceipt,
	from, through int64,
	retained map[int64][sha256.Size]byte,
	newlyShortened map[int64]bool,
	kind PromptChangeReceiptKind,
	reason, rev string,
) []PromptChangeReceipt {
	var excluded []int64
	for ord := range retained {
		if ord >= from && ord <= through && !newlyShortened[ord] {
			excluded = append(excluded, ord)
		}
	}
	slices.Sort(excluded)
	curStart := from
	for _, ord := range excluded {
		if ord > curStart {
			receipts = append(receipts, PromptChangeReceipt{
				Kind:       kind,
				Tier:       PromptSourceTierHistory,
				OrdFrom:    curStart,
				OrdThrough: ord - 1,
				Reason:     reason,
				Revision:   rev,
			})
		}
		curStart = ord + 1
	}
	if curStart <= through {
		receipts = append(receipts, PromptChangeReceipt{
			Kind:       kind,
			Tier:       PromptSourceTierHistory,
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
// content digest between two succeeded requests.
func appendSummaryReceipts(
	receipts []PromptChangeReceipt,
	prev, cur []HistorySummaryState,
	change, rev string,
) ([]PromptChangeReceipt, bool) {
	reason := change
	if reason == "" {
		reason = HistoryCutChangeViewChanged
	}
	prevByID := make(map[string]HistorySummaryState, len(prev))
	for _, s := range prev {
		prevByID[s.SourceID] = s
	}
	curByID := make(map[string]HistorySummaryState, len(cur))
	var changedIDs []string
	for _, s := range cur {
		curByID[s.SourceID] = s
		if prior, existed := prevByID[s.SourceID]; !existed || prior != s {
			changedIDs = append(changedIDs, s.SourceID)
		}
	}
	for _, p := range prev {
		if _, stillPresent := curByID[p.SourceID]; !stillPresent {
			changedIDs = append(changedIDs, p.SourceID)
		}
	}
	for _, sid := range changedIDs {
		receipts = append(receipts, PromptChangeReceipt{
			Kind:     ReceiptSummaryPublished,
			Tier:     PromptSourceTierHistory,
			SourceID: sid,
			Reason:   reason,
			Revision: rev,
		})
	}
	return receipts, len(changedIDs) > 0
}

// appendAnchorReceipts records host texts that a cut moved, added or took out
// with the row they stand after. Without a cut, or with another text, the change
// has another cause and gets no receipt here.
func appendAnchorReceipts(receipts []PromptChangeReceipt, prev, cur []HistoryAnchoredState, change, rev string) []PromptChangeReceipt {
	if change == "" {
		return receipts
	}
	moved := func(id string) {
		receipts = append(receipts, PromptChangeReceipt{
			Kind: ReceiptAnchorMoved, Tier: PromptSourceTierHistory, SourceID: id, Reason: change, Revision: rev,
		})
	}
	find := func(in []HistoryAnchoredState, id string) int {
		return slices.IndexFunc(in, func(a HistoryAnchoredState) bool { return a.SourceID == id })
	}
	for _, a := range cur {
		i := find(prev, a.SourceID)
		if i < 0 || prev[i].Digest == a.Digest && prev[i].AfterOrd != a.AfterOrd {
			moved(a.SourceID)
		}
	}
	for _, a := range prev {
		if find(cur, a.SourceID) < 0 {
			moved(a.SourceID)
		}
	}
	return receipts
}

func appendCoverageNoticeReceipts(
	receipts []PromptChangeReceipt,
	prev, cur []HistoryCoverageNoticeState,
	fitOmissions []HistoryOmissionInterval,
	change, rev string,
) []PromptChangeReceipt {
	reason := change
	if reason == "" {
		reason = "omission_changed"
	}
	prevByID := make(map[string]HistoryCoverageNoticeState, len(prev))
	for _, n := range prev {
		prevByID[n.SourceID] = n
	}
	curByID := make(map[string]HistoryCoverageNoticeState, len(cur))
	changedIntervals := slices.Clone(fitOmissions)
	var changedNoticeIDs []string
	for _, n := range cur {
		curByID[n.SourceID] = n
		if prior, existed := prevByID[n.SourceID]; !existed || prior != n {
			changedNoticeIDs = append(changedNoticeIDs, n.SourceID)
			if n.From > 0 && n.Through >= n.From {
				changedIntervals = append(changedIntervals, HistoryOmissionInterval{From: n.From, Through: n.Through})
			}
		}
	}
	for _, p := range prev {
		if _, stillPresent := curByID[p.SourceID]; !stillPresent {
			changedNoticeIDs = append(changedNoticeIDs, p.SourceID)
		}
	}
	for _, iv := range MergeOmissionIntervals(changedIntervals) {
		receipts = append(receipts, PromptChangeReceipt{
			Kind:       ReceiptOmissionInterval,
			Tier:       PromptSourceTierHistory,
			OrdFrom:    iv.From,
			OrdThrough: iv.Through,
			Reason:     reason,
			Revision:   rev,
		})
	}
	for _, sid := range changedNoticeIDs {
		receipts = append(receipts, PromptChangeReceipt{
			Kind:     ReceiptOmissionInterval,
			Tier:     PromptSourceTierHistory,
			SourceID: sid,
			Reason:   reason,
			Revision: rev,
		})
	}
	return receipts
}

// MergeOmissionIntervals normalizes and merges overlapping or adjacent omission
// intervals into sorted disjoint ranges.
func MergeOmissionIntervals(raw []HistoryOmissionInterval) []HistoryOmissionInterval {
	if len(raw) == 0 {
		return nil
	}
	filtered := make([]HistoryOmissionInterval, 0, len(raw))
	for _, iv := range raw {
		if iv.From > 0 && iv.Through >= iv.From {
			filtered = append(filtered, iv)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	slices.SortFunc(filtered, func(a, b HistoryOmissionInterval) int {
		if a.From != b.From {
			if a.From < b.From {
				return -1
			}
			return 1
		}
		if a.Through < b.Through {
			return -1
		}
		if a.Through > b.Through {
			return 1
		}
		return 0
	})
	out := []HistoryOmissionInterval{filtered[0]}
	for _, iv := range filtered[1:] {
		last := &out[len(out)-1]
		if iv.From <= last.Through+1 {
			if iv.Through > last.Through {
				last.Through = iv.Through
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

func buildDisjointReceipts(ords []int64, kind PromptChangeReceiptKind, reason string) []PromptChangeReceipt {
	if len(ords) == 0 {
		return nil
	}
	slices.Sort(ords)
	ords = slices.Compact(ords)
	var out []PromptChangeReceipt
	start, end := ords[0], ords[0]
	for _, ord := range ords[1:] {
		if ord == end+1 {
			end = ord
			continue
		}
		out = append(out, PromptChangeReceipt{
			Kind:       kind,
			Tier:       PromptSourceTierHistory,
			OrdFrom:    start,
			OrdThrough: end,
			Reason:     reason,
		})
		start, end = ord, ord
	}
	out = append(out, PromptChangeReceipt{
		Kind:       kind,
		Tier:       PromptSourceTierHistory,
		OrdFrom:    start,
		OrdThrough: end,
		Reason:     reason,
	})
	return out
}

func ordInOmissionIntervals(ord int64, intervals []HistoryOmissionInterval) bool {
	for _, iv := range intervals {
		if iv.From <= ord && ord <= iv.Through {
			return true
		}
	}
	return false
}

func ordInNoticeStates(ord int64, notices []HistoryCoverageNoticeState) bool {
	for _, n := range notices {
		if n.From > 0 && n.From <= ord && ord <= n.Through {
			return true
		}
	}
	return false
}

// AddedAtEnd returns the rows of sent, in the order of the request, that stand
// behind every row the request before it had. The place decides, not the ord: a
// settled answer joins behind rows with a higher one. Without a row in common
// there is no such place, and the result is empty.
func AddedAtEnd[K comparable, V any](sent []K, before map[K]V) []K {
	for i := len(sent) - 1; i >= 0; i-- {
		if _, existed := before[sent[i]]; existed {
			return sent[i+1:]
		}
	}
	return nil
}

// diffRetainedRows separates retained-suffix mutations/unexplained removals or
// insertions, rows that reappear because an earlier cut or summary moved back,
// and previously preserved rows (such as a prior user intent) that folded back
// under an existing compaction summary outside the summary-published range.
func diffRetainedRows(prev, cur HistoryCutState, summaryCoveredFrom, summaryCoveredThrough int64) (changed []int64, reappeared []int64, newlyCovered []int64) {
	accountedCut := func(ord int64) bool {
		return (cur.TailOrd > 0 && ord < cur.TailOrd) ||
			(cur.WorkingSetOrd > 0 && ord < cur.WorkingSetOrd) ||
			(cur.FitOrd > 0 && ord < cur.FitOrd) ||
			ordInOmissionIntervals(ord, cur.Omissions)
	}
	for ord, prevDig := range prev.RetainedDigests {
		if curDig, ok := cur.RetainedDigests[ord]; ok {
			if curDig != prevDig {
				changed = append(changed, ord)
			}
			continue
		}
		if ord <= cur.CoveredThroughOrd {
			if summaryCoveredFrom > 0 && ord >= summaryCoveredFrom && ord <= summaryCoveredThrough {
				continue
			}
			newlyCovered = append(newlyCovered, ord)
			continue
		}
		if !accountedCut(ord) {
			changed = append(changed, ord)
		}
	}
	prevWatermark := max(prev.LastRetainedOrd, prev.CoveredThroughOrd)
	added := AddedAtEnd(cur.RetainedOrds, prev.RetainedDigests)
	for ord := range cur.RetainedDigests {
		if ord > prevWatermark {
			continue
		}
		if _, existed := prev.RetainedDigests[ord]; existed || slices.Contains(added, ord) {
			continue
		}
		prevCut := ord <= prev.CoveredThroughOrd ||
			(prev.TailOrd > 0 && ord < prev.TailOrd) ||
			(prev.WorkingSetOrd > 0 && ord < prev.WorkingSetOrd) ||
			(prev.FitOrd > 0 && ord < prev.FitOrd) ||
			ordInNoticeStates(ord, prev.Notices) ||
			ordInOmissionIntervals(ord, prev.Omissions)
		if prevCut {
			reappeared = append(reappeared, ord)
		} else {
			changed = append(changed, ord)
		}
	}
	return changed, reappeared, newlyCovered
}
