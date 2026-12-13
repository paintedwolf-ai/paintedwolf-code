package history

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type sessionContinuityState struct {
	prior           PriorHistorySnapshot
	pendingReceipts []modelcall.PromptChangeReceipt
	lastDecision    HistoryContinuityDecision
	hasDecision     bool
}

type continuityEvaluation struct {
	nextSnap  PriorHistorySnapshot
	decision  HistoryContinuityDecision
	hadPrior  bool
	regressed bool
}

// continuityTracker retains per-session authoritative digests (never prompt
// text) and pending scoped continuity receipts committed only after a
// projection renders cleanly at a non-regressing revision.
type continuityTracker struct {
	mu       sync.Mutex
	sessions scopedstore.LRU[sessionContinuityState]
}

// isOlderSnapshotRevision reports whether next is strictly older than prev
// when concurrent readers interleave across store revisions.
func isOlderSnapshotRevision(prev, next PriorHistorySnapshot) bool {
	if prev.TranscriptSeq > 0 && next.TranscriptSeq > 0 {
		if next.TranscriptSeq < prev.TranscriptSeq {
			return true
		}
		if next.TranscriptSeq > prev.TranscriptSeq {
			return false
		}
	}
	return prev.Generation > 0 && next.Generation < prev.Generation
}

func sameSnapshotRevision(a, b PriorHistorySnapshot) bool {
	return a.TranscriptSeq == b.TranscriptSeq &&
		a.Generation == b.Generation &&
		a.CoveredThroughOrd == b.CoveredThroughOrd &&
		a.RenderingAuthority == b.RenderingAuthority
}

// evaluate computes continuity against the stored prior snapshot without
// mutating session state or queueing receipts before rendering succeeds.
func (c *continuityTracker) evaluate(
	sessionID string,
	snap store.HistorySnapshot,
	renderingAuthority string,
	now time.Time,
) (continuityEvaluation, error) {
	nextSnap, err := SnapshotFromHistorySnapshot(snap, renderingAuthority, now)
	if err != nil {
		return continuityEvaluation{}, err
	}
	c.mu.Lock()
	prev, hadPrior := c.sessions.Load(sessionID)
	c.mu.Unlock()

	if hadPrior && isOlderSnapshotRevision(prev.prior, nextSnap) {
		return continuityEvaluation{
			nextSnap:  nextSnap,
			decision:  unprovableDecision(0, 0, "stale_interleaved_snapshot"),
			hadPrior:  true,
			regressed: true,
		}, nil
	}
	var dec HistoryContinuityDecision
	if hadPrior {
		dec, err = ValidateHistoryContinuityFromSnapshot(&prev.prior, snap, renderingAuthority, now, 0)
		if err != nil {
			return continuityEvaluation{}, err
		}
	}
	return continuityEvaluation{
		nextSnap: nextSnap,
		decision: dec,
		hadPrior: hadPrior,
	}, nil
}

// commit persists the evaluated snapshot and queues its scoped receipts only
// after projection rendering succeeds and only if no newer revision has
// committed in the meantime.
func (c *continuityTracker) commit(sessionID string, eval continuityEvaluation) bool {
	if eval.regressed {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, hadCur := c.sessions.Load(sessionID)
	if hadCur {
		if isOlderSnapshotRevision(cur.prior, eval.nextSnap) {
			return false
		}
		if sameSnapshotRevision(cur.prior, eval.nextSnap) {
			return false
		}
	}
	state := sessionContinuityState{
		prior:        eval.nextSnap,
		lastDecision: eval.decision,
		hasDecision:  eval.hadPrior,
	}
	if eval.hadPrior && len(eval.decision.Receipts) > 0 {
		state.pendingReceipts = append(slices.Clone(cur.pendingReceipts), eval.decision.Receipts...)
	} else if len(cur.pendingReceipts) > 0 {
		state.pendingReceipts = slices.Clone(cur.pendingReceipts)
	}
	c.sessions.Store(sessionID, state)
	return true
}

func (c *continuityTracker) takePendingReceipts(sessionID string) []modelcall.PromptChangeReceipt {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.sessions.Load(sessionID)
	if !ok || len(st.pendingReceipts) == 0 {
		return nil
	}
	out := slices.Clone(st.pendingReceipts)
	st.pendingReceipts = nil
	c.sessions.Store(sessionID, st)
	return out
}

func (c *continuityTracker) lastDecision(sessionID string) (HistoryContinuityDecision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.sessions.Load(sessionID)
	if !ok || !st.hasDecision {
		return HistoryContinuityDecision{}, false
	}
	return st.lastDecision, true
}

func (c *continuityTracker) priorSnapshot(sessionID string) (PriorHistorySnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.sessions.Load(sessionID)
	if !ok {
		return PriorHistorySnapshot{}, false
	}
	return st.prior, true
}

func (c *continuityTracker) forget(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions.Delete(sessionID)
}

func readHistorySnapshot(ctx context.Context, m *Service, sess *api.Session, maxRows int) (store.HistorySnapshot, bool, error) {
	reader, ok := m.compactionStore.(store.HistorySnapshotReader)
	if !ok {
		return store.HistorySnapshot{}, false, nil
	}
	if _, isSQLTranscript := m.transcriptStore.(store.TranscriptRepository); !isSQLTranscript {
		return store.HistorySnapshot{}, false, nil
	}
	snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, maxRows)
	if err != nil {
		return store.HistorySnapshot{}, false, err
	}
	return snap, true, nil
}

func renderingAuthorityKey(ctx context.Context, m *Service, sess *api.Session, cfg compaction.CompactionConfig) string {
	recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
	provider, model := m.Model(ctx, sess)
	return fmt.Sprintf("recall=%t|provider=%s|model=%s|window=%d|hard=%d|target=%d",
		recall, provider, model, cfg.ModelContextWindow, cfg.HardCeilingTokens, cfg.TargetTokens)
}

func projectFromConsistentSnapshot(
	ctx context.Context,
	m *Service,
	sess *api.Session,
	snap store.HistorySnapshot,
	cfg compaction.CompactionConfig,
	refresh bool,
) ([]api.Message, store.HistorySnapshot, continuityEvaluation, bool, error) {
	authority := renderingAuthorityKey(ctx, m, sess, cfg)
	eval, err := m.continuity.evaluate(sess.ID, snap, authority, time.Now().UTC())
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	if eval.hadPrior && !eval.regressed && eval.decision.ReprojectCanonical {
		switch eval.decision.State {
		case HistoryContinuityLostBoundary, HistoryContinuityCoveredSourceChanged, HistoryContinuityUnprovable:
			m.cutoffs.sessions.Delete(sess.ID)
		}
	}
	if snap.View == nil || snap.View.Generation < sess.CompactionGeneration {
		rows, tailAdvanced, err := loadBoundedCanonicalFromSlice(ctx, m, sess, snap.Canonical, snap.CurrentIntentRow, snap.Truncated, cfg, refresh)
		if err != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
		}
		if refresh && tailAdvanced {
			if promoted, ok, adoptErr := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryNecessaryCut); adoptErr != nil {
				return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, adoptErr
			} else if ok && promoted != nil {
				return reprojectAfterSnapshotPromotion(ctx, m, sess, cfg)
			}
		}
		snap.View = nil
		snap.ViewCurrent = false
		return rows, snap, eval, true, nil
	}
	if !snap.ViewCurrent {
		if refresh {
			m.Schedule(ctx, sess)
		}
		rows, tailAdvanced, err := loadBoundedCanonicalFromSlice(ctx, m, sess, snap.Canonical, snap.CurrentIntentRow, snap.Truncated, cfg, refresh)
		if err != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
		}
		if refresh && tailAdvanced {
			if promoted, ok, adoptErr := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryNecessaryCut); adoptErr != nil {
				return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, adoptErr
			} else if ok && promoted != nil {
				return reprojectAfterSnapshotPromotion(ctx, m, sess, cfg)
			}
		}
		snap.View = nil
		snap.ViewCurrent = false
		return rows, snap, eval, true, nil
	}
	// Background publication may advance the caller's session snapshot.
	sess.CompactionGeneration = snap.View.Generation
	if restored, ok, err := restoreCanonicalTailFromCanonical(ctx, m, sess, snap.View, snap.Canonical, snap.CurrentIntentRow, cfg); err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	} else if ok {
		return restored, snap, eval, true, nil
	}
	rows, cutAdvanced, err := loadViewHistoryFromSnapshot(ctx, m, sess, snap, cfg, refresh)
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	if refresh && cutAdvanced {
		if promoted, ok, adoptErr := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryNecessaryCut); adoptErr != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, adoptErr
		} else if ok && promoted != nil {
			return reprojectAfterSnapshotPromotion(ctx, m, sess, cfg)
		}
	}
	return rows, snap, eval, true, nil
}

func reprojectAfterSnapshotPromotion(
	ctx context.Context,
	m *Service,
	sess *api.Session,
	cfg compaction.CompactionConfig,
) ([]api.Message, store.HistorySnapshot, continuityEvaluation, bool, error) {
	bounds := canonicalTailBounds(cfg)
	newSnap, hasSnap, err := readHistorySnapshot(ctx, m, sess, bounds.maxRows)
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	if hasSnap {
		return projectFromConsistentSnapshot(ctx, m, sess, newSnap, cfg, false)
	}
	rows, err := projectFallbackRevalidated(ctx, m, sess, false)
	return rows, store.HistorySnapshot{}, continuityEvaluation{}, false, err
}

func loadViewHistoryFromSnapshot(
	ctx context.Context,
	m *Service,
	sess *api.Session,
	snap store.HistorySnapshot,
	cfg compaction.CompactionConfig,
	refresh bool,
) ([]api.Message, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	view := snap.View
	canonical := snap.Canonical
	covered := view.CoveredThroughOrd
	bounds := canonicalTailBounds(cfg)
	tail, truncated, limitDim := trimCanonicalTailWithLimit(canonical, bounds, viewTailStop(covered, activeTurnAllocation(cfg)))
	truncated = truncated || (snap.Truncated && len(tail) > 0 && tail[0].Ord > covered+1)
	tail, truncated, tailAdvanced := m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, truncated, limitDim, bounds)
	oldest := int64(0)
	if len(tail) > 0 {
		oldest = tail[0].Ord
	}
	if _, ok := api.LastUserIntentMessage(tail); !ok && snap.CurrentIntentRow != nil && api.IsUserIntentMessage(*snap.CurrentIntentRow) {
		tail = messageview.PreserveRequestIntent(tail, []api.Message{*snap.CurrentIntentRow})
	}
	workStart, workAdvanced := m.cutoffs.holdWorkingSetWithAdvance(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, activeTurnAllocation(cfg))
	splice := planViewSplice(tail, view, workStart)
	viewBounds := indexDraftExchanges(view.Messages)
	byID := make(map[string]api.Message, len(canonical))
	for _, msg := range canonical {
		if msg.ID != "" {
			byID[msg.ID] = msg
		}
	}
	var out []api.Message
	for _, row := range view.Messages {
		if row.Ord <= 0 || row.Role != api.MessageRoleAssistant || row.CompactedChunk != nil || viewBounds.maxOrdFor(row) > splice.replacedThrough {
			continue
		}
		if canonRow, ok := byID[row.ID]; ok {
			out = append(out, canonRow)
			continue
		}
		if survivor, ok := snap.ViewSurvivorRows[row.ID]; ok {
			out = append(out, survivor)
		}
	}
	if truncated {
		retained := make([]api.Message, 0, len(out)+len(tail))
		retained = append(retained, out...)
		retained = append(retained, tail...)
		notices, err := tailOmissionNotices(ctx, m.recallAvailable, sess, covered, oldest, retained)
		if err != nil {
			return nil, false, err
		}
		if len(notices) > 0 {
			if refresh {
				m.Schedule(ctx, sess)
			}
			return append(out, insertHistoryCoverageNotices(tail, notices, oldest)...), tailAdvanced || workAdvanced, nil
		}
	}
	return append(out, tail...), tailAdvanced || workAdvanced, nil
}

func loadBoundedCanonicalFromSlice(
	ctx context.Context,
	m *Service,
	sess *api.Session,
	canonical []api.Message,
	currentIntent *api.Message,
	snapshotTruncated bool,
	cfg compaction.CompactionConfig,
	refresh bool,
) ([]api.Message, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	bounds := canonicalTailBounds(cfg)
	history, truncated, limitDim := trimCanonicalTailWithLimit(canonical, bounds, nil)
	truncated = truncated || (snapshotTruncated && len(history) > 0 && history[0].Ord > 1)
	var tailAdvanced bool
	history, _, tailAdvanced = m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, nil), sess.ID, history, truncated, limitDim, bounds)
	if len(history) == 0 {
		if snapshotTruncated && currentIntent != nil && api.IsUserIntentMessage(*currentIntent) {
			history = []api.Message{*currentIntent}
			if refresh {
				m.Schedule(ctx, sess)
			}
		}
		return history, tailAdvanced, nil
	}
	if history[0].Ord <= 1 {
		return history, tailAdvanced, nil
	}
	firstTailOrd := history[0].Ord
	if currentIntent != nil && api.IsUserIntentMessage(*currentIntent) {
		history = messageview.PreserveRequestIntent(history, []api.Message{*currentIntent})
	}
	if refresh {
		m.Schedule(ctx, sess)
	}
	notices, err := tailOmissionNotices(ctx, m.recallAvailable, sess, 0, firstTailOrd, history)
	if err != nil || len(notices) == 0 {
		return history, tailAdvanced, err
	}
	return insertHistoryCoverageNotices(history, notices, firstTailOrd), tailAdvanced, nil
}
