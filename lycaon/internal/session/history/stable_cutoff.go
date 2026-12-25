package history

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// PrefixGridRowStep is the preferred spacing of cutoffs on canonical ordinals.
// Ordinals may have gaps and exchanges vary, so it is a preference, not a promise.
const PrefixGridRowStep = 32

// Reasons a cutoff changed, reported with each request's history facts.
const (
	cutoffRebuilt        = "state_rebuilt"
	cutoffViewChanged    = "view_changed"
	cutoffConfigChanged  = "config_changed"
	cutoffLineageChanged = "lineage_changed"
	cutoffTailAdvanced   = "tail_advanced"
	cutoffWorkAdvanced   = "working_set_advanced"
	cutoffFitAdvanced    = "fit_advanced"
)

// Limiting dimensions that force a cutoff advance.
const (
	cutoffLimitRows   = "rows"
	cutoffLimitTokens = "tokens"
	cutoffLimitBytes  = "bytes"
)

// lessReserve shrinks an allocation by the room a forced advance aims to free.
// A small allocation keeps most of itself rather than collapsing to its last exchange.
func (a workingSetAllocation) lessReserve() workingSetAllocation {
	return workingSetAllocation{
		rows:   a.rows - min(PrefixGridRowStep, a.rows/2),
		tokens: a.tokens - min(max(2048, a.tokens/16), a.tokens/4),
		bytes:  a.bytes - min(max(8192, a.bytes/16), a.bytes/4),
	}
}

// fittingStart returns the first index whose suffix stays within alloc.
func fittingStart(rows []api.Message, alloc workingSetAllocation) int {
	start, _ := fittingStartWithDimension(rows, alloc)
	return start
}

// fittingStartWithDimension returns the first index whose suffix stays within
// alloc and the limiting dimension that triggered the cut, if any.
func fittingStartWithDimension(rows []api.Message, alloc workingSetAllocation) (int, string) {
	var used workingSetUsage
	for i := len(rows) - 1; i >= 0; i-- {
		if isProjectedHistoryMetadata(rows[i]) {
			continue
		}
		used.add(rows[i])
		if dim := used.exceededDimension(alloc); dim != "" {
			return i + 1, dim
		}
	}
	return 0, ""
}

// firstAtOrAfter returns the index of the first canonical row at or after ord.
func firstAtOrAfter(rows []api.Message, ord int64) int {
	bounds := indexDraftExchanges(rows)
	for i := range rows {
		if rows[i].Ord > 0 && bounds.minOrd(rows[i]) >= ord {
			return i
		}
	}
	return len(rows)
}

// advanceCutoff moves past floor toward the reserve target, preferring the
// nearest canonical grid anchor where feasible without erasing feasible reserve
// or dropping extra history beyond the policy reserve. Hard budgets are met by
// floor; the reserve is best effort, and the latest exchange stays whole
// however little room that leaves.
func advanceCutoff(rows []api.Message, alloc workingSetAllocation, floor int) int {
	bounds := indexDraftExchanges(rows)
	protected := latestExchangeStart(rows)
	reserveAlloc := alloc.lessReserve()
	pick := max(floor, fittingStart(rows, reserveAlloc))
	pickStart := min(completeExchangeStart(rows, pick), protected)
	if pick < len(rows) && gridWindowCapable(rows, alloc, floor, protected) {
		anchor := firstAtOrAfter(rows, (bounds.minOrd(rows[pick])+PrefixGridRowStep/2)/PrefixGridRowStep*PrefixGridRowStep)
		if anchor <= floor && floor < len(rows) {
			anchor = firstAtOrAfter(rows, (bounds.minOrd(rows[floor])/PrefixGridRowStep+1)*PrefixGridRowStep)
		}
		if anchor > floor && anchor <= protected {
			anchorStart := min(completeExchangeStart(rows, anchor), protected)
			if anchorStart < protected || pickStart == protected {
				if anchorStart >= pickStart {
					if forwardGridAnchorEligible(rows, pickStart, anchorStart) {
						return anchorStart
					}
				} else if denseGridAnchorEligible(rows, alloc, reserveAlloc, floor, anchorStart) {
					return anchorStart
				}
			}
		}
	}
	return pickStart
}

// gridWindowCapable reports whether the feasible window from floor can free a
// full grid stride while still retaining the protected latest exchange.
func gridWindowCapable(rows []api.Message, alloc workingSetAllocation, floor, protected int) bool {
	if alloc.rows <= PrefixGridRowStep {
		return false
	}
	protectedRows := canonicalSuffixUsage(rows, protected).rows
	return canonicalSuffixUsage(rows, floor).rows >= PrefixGridRowStep+protectedRows
}

// forwardGridAnchorEligible reports whether a forward grid snap (anchorStart >= pickStart)
// preserves useful surviving history instead of collapsing a constrained window.
func forwardGridAnchorEligible(rows []api.Message, pickStart, anchorStart int) bool {
	if anchorStart == pickStart {
		return true
	}
	pickUsed := canonicalSuffixUsage(rows, pickStart)
	anchorUsed := canonicalSuffixUsage(rows, anchorStart)
	return anchorUsed.rows*3 >= pickUsed.rows &&
		anchorUsed.tokens*3 >= pickUsed.tokens &&
		anchorUsed.bytes*3 >= pickUsed.bytes
}

// denseGridAnchorEligible reports whether a backward grid snap (anchorStart < pickStart)
// is eligible to preserve dense phase alignment or an initial shared tail grid.
// It requires dense canonical ordinals across the full feasible window starting
// at floor (covering both the proposed discarded portion and surviving suffix),
// hard-budget satisfaction, and at least half of the policy reserve remaining
// as headroom in every binding dimension.
func denseGridAnchorEligible(rows []api.Message, alloc, reserveAlloc workingSetAllocation, floor, anchorStart int) bool {
	if anchorStart <= floor || !denseCanonicalOrdinals(rows, floor) {
		return false
	}
	used := canonicalSuffixUsage(rows, anchorStart)
	if used.exceeds(alloc) {
		return false
	}
	return headroomRetainsHalfReserve(alloc.rows, reserveAlloc.rows, used.rows) &&
		headroomRetainsHalfReserve(alloc.tokens, reserveAlloc.tokens, used.tokens) &&
		headroomRetainsHalfReserve(alloc.bytes, reserveAlloc.bytes, used.bytes)
}

func headroomRetainsHalfReserve(limit, reserveLimit, used int) bool {
	if limit <= 0 || used <= reserveLimit {
		return true
	}
	reserve := limit - reserveLimit
	return (limit - used) >= (reserve+1)/2
}

func canonicalSuffixUsage(rows []api.Message, from int) workingSetUsage {
	var used workingSetUsage
	for i := max(0, from); i < len(rows); i++ {
		if !isProjectedHistoryMetadata(rows[i]) {
			used.add(rows[i])
		}
	}
	return used
}

func denseCanonicalOrdinals(rows []api.Message, from int) bool {
	var prev int64
	for i := max(0, from); i < len(rows); i++ {
		if isProjectedHistoryMetadata(rows[i]) || rows[i].Ord <= 0 {
			continue
		}
		if prev > 0 && rows[i].Ord != prev+1 {
			return false
		}
		prev = rows[i].Ord
	}
	return prev > 0
}

// selectCutoffWithDimension keeps a held ordinal while the rows from it fit,
// and otherwise advances and reports the limiting dimension; it never
// recomputes a minimal cutoff per request.
func selectCutoffWithDimension(rows []api.Message, alloc workingSetAllocation, held int64) (int, bool, string) {
	feasible, dim := fittingStartWithDimension(rows, alloc)
	if from := firstAtOrAfter(rows, held); from >= feasible && from < len(rows) {
		return min(completeExchangeStart(rows, from), latestExchangeStart(rows)), false, ""
	}
	return advanceCutoff(rows, alloc, feasible), true, dim
}

// cutoffKey scopes held cutoffs to one published view and effective fit config.
type cutoffKey struct {
	generation           int
	provider, model      string
	window, hard, target int
}

// cutoffMark names a retained row by stable identity, not slice position.
type cutoffMark struct {
	ord int64
	id  string
}

func markRow(row api.Message) cutoffMark { return cutoffMark{ord: row.Ord, id: row.ID} }

// cutoffState is rebuildable projection state, never coverage or authority.
type cutoffState struct {
	key             cutoffKey
	tail, work, fit cutoffMark
	// bodies is the last ordinal whose recorded tool body later requests replay
	// as a recoverable projection.
	bodies            int64
	coveredOrd        int64
	coveredID         string
	change            string
	limitingDimension string
	notices           []coverageNoticeSnapshot
	prev              *cutoffState
}

// note records why a cutoff moved without hiding a pending reset reason.
func (st *cutoffState) note(reason, dim string) {
	if st.change == "" {
		st.change = reason
		st.limitingDimension = dim
	} else if st.limitingDimension == "" && dim != "" {
		st.limitingDimension = dim
	}
}

func (st cutoffState) lineageHolds(rows []api.Message) bool {
	last := int64(0)
	for _, row := range rows {
		last = max(last, row.Ord)
	}
	if last == 0 {
		return true
	}
	return !slices.ContainsFunc([]cutoffMark{st.tail, st.work, st.fit}, func(mark cutoffMark) bool {
		if mark.ord == 0 {
			return false
		}
		return mark.ord > last || slices.ContainsFunc(rows, func(row api.Message) bool { return row.Ord == mark.ord && row.ID != mark.id })
	})
}

// cutoffTracker holds one bounded cutoff record per session. Losing a record
// costs one explained reset; selection rebuilds from canonical anchors.
type cutoffTracker struct {
	mu       sync.Mutex
	sessions scopedstore.LRU[cutoffState]
}

func (t *cutoffTracker) update(sessionID string, key cutoffKey, rows []api.Message, apply func(*cutoffState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, found := t.sessions.Load(sessionID)
	prevCopy := st
	prevCopy.prev = nil
	switch {
	case !found:
		st = cutoffState{key: key, change: cutoffRebuilt}
	case st.key.generation != key.generation:
		st = cutoffState{key: key, change: cutoffViewChanged, notices: prevCopy.notices, prev: &prevCopy}
	case st.key != key:
		st = cutoffState{key: key, change: cutoffConfigChanged, notices: prevCopy.notices, prev: &prevCopy}
	case !st.lineageHolds(rows):
		st = cutoffState{key: key, change: cutoffLineageChanged, notices: prevCopy.notices, prev: &prevCopy}
	default:
		if st.prev == nil {
			st.prev = &prevCopy
		}
	}
	apply(&st)
	t.sessions.Store(sessionID, st)
}

func (t *cutoffTracker) heldWorkingSet(sessionID string) int64 {
	st, _ := t.sessions.Load(sessionID)
	return st.work.ord
}

func (t *cutoffTracker) hasSession(sessionID string) bool {
	_, found := t.sessions.Load(sessionID)
	return found
}

// takeFactsAndReceipts reports the current cutoffs, disjoint omissions, and
// scoped change receipts for the transition since the previous dispatch.
func (t *cutoffTracker) takeFactsAndReceipts(sessionID string, view *store.CompactionView, original, fitted []api.Message) (modelcall.HistoryCutFacts, []modelcall.PromptChangeReceipt) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, found := t.sessions.Load(sessionID)
	curNotices := snapshotCoverageNotices(fitted)
	fitOmissions := disjointOmissionIntervals(original, fitted)
	omissions := fittedOmissionIntervals(fitOmissions, curNotices)
	if !found {
		if view == nil && len(omissions) == 0 && len(curNotices) == 0 {
			return modelcall.HistoryCutFacts{}, nil
		}
		facts := modelcall.HistoryCutFacts{Omissions: omissions}
		if view != nil {
			facts.Generation = view.Generation
			facts.CoveredThroughOrd = view.CoveredThroughOrd
			facts.CoveredThroughID = view.CoveredThroughID
		}
		cur := cutoffState{key: cutoffKey{generation: facts.Generation}, notices: curNotices}
		return facts, buildCutoffReceipts(cutoffState{}, cur, view, fitOmissions, curNotices, fitted)
	}
	var prev cutoffState
	if st.prev != nil {
		prev = *st.prev
	} else {
		prev.notices = st.notices
	}
	if view != nil {
		st.coveredOrd = view.CoveredThroughOrd
		st.coveredID = view.CoveredThroughID
	}
	receipts := buildCutoffReceipts(prev, st, view, fitOmissions, curNotices, fitted)
	facts := modelcall.HistoryCutFacts{
		Generation:        st.key.generation,
		CoveredThroughOrd: st.coveredOrd,
		CoveredThroughID:  st.coveredID,
		TailOrd:           st.tail.ord,
		WorkingSetOrd:     st.work.ord,
		FitOrd:            st.fit.ord,
		BodiesOrd:         st.bodies,
		Change:            st.change,
		LimitingDimension: st.limitingDimension,
		Omissions:         omissions,
	}
	st.notices = curNotices
	st.change = ""
	st.limitingDimension = ""
	st.prev = nil
	t.sessions.Store(sessionID, st)
	return facts, receipts
}

func (m *Service) cutoffKey(ctx context.Context, sess *api.Session, cfg compaction.CompactionConfig, view *store.CompactionView) cutoffKey {
	generation := 0
	if view != nil {
		generation = view.Generation
	}
	provider, model := m.Model(ctx, sess)
	return cutoffKey{generation: generation, provider: provider, model: model,
		window: cfg.ModelContextWindow, hard: cfg.HardCeilingTokens, target: cfg.TargetTokens}
}

// holdCanonicalTail keeps the bounded tail's first row across appends. A read
// that hard bounds cut below the held row forces one anchored advance.
func (t *cutoffTracker) holdTail(key cutoffKey, sessionID string, rows []api.Message, truncated bool, limitDim string, bounds tailWindowBounds) ([]api.Message, bool, bool) {
	if len(rows) == 0 {
		return rows, truncated, false
	}
	alloc := workingSetAllocation{rows: bounds.maxRows, tokens: bounds.maxTokens, bytes: bounds.maxBytes}
	exchangeBounds := indexDraftExchanges(rows)
	out, cut, advanced := rows, truncated, false
	t.update(sessionID, key, rows, func(st *cutoffState) {
		firstOrd := exchangeBounds.minOrd(rows[0])
		if truncated && st.tail.ord < firstOrd {
			st.tail = exchangeBounds.mark(rows[advanceCutoff(rows, alloc, 0)])
			dim := limitDim
			if dim == "" {
				_, dim = fittingStartWithDimension(rows, alloc.lessReserve())
			}
			st.note(cutoffTailAdvanced, dim)
			advanced = true
		}
		if st.tail.ord > firstOrd {
			if at := firstAtOrAfter(rows, st.tail.ord); at < len(rows) {
				out, cut = rows[at:], true
			}
		}
	})
	return out, cut, advanced
}

// holdWorkingSet returns the first ordinal of the canonical recent suffix.
func (t *cutoffTracker) holdWorkingSet(key cutoffKey, sessionID string, rows []api.Message, alloc workingSetAllocation) int64 {
	start, _ := t.holdWorkingSetWithAdvance(key, sessionID, rows, alloc)
	return start
}

func (t *cutoffTracker) holdWorkingSetWithAdvance(key cutoffKey, sessionID string, rows []api.Message, alloc workingSetAllocation) (int64, bool) {
	idx := api.UserIntentBoundary(rows) - 1
	if idx < 0 || rows[idx].Ord <= 0 {
		return 0, false
	}
	start := rows[idx].Ord + 1
	after := rows[idx+1:]
	bounds := indexDraftExchanges(after)
	advanced := false
	t.update(sessionID, key, rows, func(st *cutoffState) {
		boundary := selectWorkingSetBoundary(after, alloc, st.work.ord)
		if boundary.startOrd == 0 {
			return
		}
		start = boundary.startOrd
		if boundary.advanced {
			st.note(cutoffWorkAdvanced, boundary.limitingDimension)
			advanced = true
		}
		if start > st.work.ord {
			st.work = bounds.mark(after[firstAtOrAfter(after, start)])
		}
	})
	return start, advanced
}

// noteFitCut feeds a tighter final fit back into later projection: the working
// set follows it, so summary publication can still cover what the fit omitted.
func (t *cutoffTracker) noteFit(key cutoffKey, sessionID string, rows, fitted []api.Message) {
	_, through := omittedOrdinals(rows, compaction.ContextMessagesFromAPI(fitted))
	bodies := lastProjectedBody(rows, fitted)
	if through == 0 && bodies == 0 {
		return
	}
	bounds := indexDraftExchanges(fitted)
	at := slices.IndexFunc(fitted, func(row api.Message) bool { return bounds.minOrd(row) > through })
	t.update(sessionID, key, rows, func(st *cutoffState) {
		if bodies > st.bodies {
			st.bodies = bodies
			st.note(cutoffFitAdvanced, cutoffLimitTokens)
		}
		if through == 0 || at < 0 || bounds.minOrd(fitted[at]) <= st.fit.ord {
			return
		}
		st.fit = bounds.mark(fitted[at])
		st.note(cutoffFitAdvanced, cutoffLimitTokens)
		if st.fit.ord > st.work.ord {
			st.work = st.fit
		}
	})
}

// lastProjectedBody finds the newest tool row whose body the fit replaced.
func lastProjectedBody(rows, fitted []api.Message) int64 {
	original := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.Role == api.MessageRoleTool {
			original[row.ID] = row.Content
		}
	}
	last := int64(0)
	for _, row := range fitted {
		if body, ok := original[row.ID]; ok && body != row.Content {
			last = max(last, row.Ord)
		}
	}
	return last
}

// peekWorkingSet computes the working-set boundary without mutating tracker state.
func (t *cutoffTracker) peekWorkingSet(key cutoffKey, sessionID string, rows []api.Message, alloc workingSetAllocation) int64 {
	idx := api.UserIntentBoundary(rows) - 1
	if idx < 0 || rows[idx].Ord <= 0 {
		return 0
	}
	start := rows[idx].Ord + 1
	after := rows[idx+1:]
	t.mu.Lock()
	st, found := t.sessions.Load(sessionID)
	t.mu.Unlock()
	held := int64(0)
	if found && st.key == key && st.lineageHolds(rows) {
		held = st.work.ord
	}
	if boundary := selectWorkingSetBoundary(after, alloc, held); boundary.startOrd != 0 {
		start = boundary.startOrd
	}
	return start
}

// heldFit returns the held fit and body-projection ordinals. It creates no
// record, so a request that never fitted leaves no state behind.
func (t *cutoffTracker) heldFit(key cutoffKey, sessionID string, rows []api.Message) (held, bodies int64) {
	if _, found := t.sessions.Load(sessionID); !found {
		return 0, 0
	}
	t.update(sessionID, key, rows, func(st *cutoffState) { held, bodies = st.fit.ord, st.bodies })
	return held, bodies
}

// peekHeldFit reads the held fit and body-projection ordinals without mutating tracker state.
func (t *cutoffTracker) peekHeldFit(key cutoffKey, sessionID string, rows []api.Message) (held, bodies int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, found := t.sessions.Load(sessionID)
	if !found || st.key != key || !st.lineageHolds(rows) {
		return 0, 0
	}
	return st.fit.ord, st.bodies
}

// peekTail reads the held tail ordinal without mutating tracker state.
func (t *cutoffTracker) peekTail(key cutoffKey, sessionID string, rows []api.Message) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, found := t.sessions.Load(sessionID)
	if !found || st.key != key || !st.lineageHolds(rows) {
		return 0
	}
	return st.tail.ord
}
