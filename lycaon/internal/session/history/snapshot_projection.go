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
func (c *continuityTracker) commit(sessionID string, eval continuityEvaluation) {
	if eval.regressed {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, hadCur := c.sessions.Load(sessionID)
	if hadCur {
		if isOlderSnapshotRevision(cur.prior, eval.nextSnap) {
			return
		}
		if sameSnapshotRevision(cur.prior, eval.nextSnap) {
			return
		}
	}
	state := sessionContinuityState{
		prior: eval.nextSnap,
	}
	if eval.hadPrior && len(eval.decision.Receipts) > 0 {
		state.pendingReceipts = append(slices.Clone(cur.pendingReceipts), eval.decision.Receipts...)
	} else if len(cur.pendingReceipts) > 0 {
		state.pendingReceipts = slices.Clone(cur.pendingReceipts)
	}
	c.sessions.Store(sessionID, state)
}

// takePendingReceipts returns the changes a request carries. A view published
// after its rows were loaded counts as projected, so it is not reported again.
func (c *continuityTracker) takePendingReceipts(sessionID string, view *store.CompactionView) []modelcall.PromptChangeReceipt {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.sessions.Load(sessionID)
	if !ok {
		return nil
	}
	if view != nil && view.Generation > st.prior.Generation {
		st.prior = st.prior.withView(view)
	}
	out := st.pendingReceipts
	st.pendingReceipts = nil
	c.sessions.Store(sessionID, st)
	return out
}

func (c *continuityTracker) forget(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions.Delete(sessionID)
}

func (m *Service) renderingAuthorityKey(ctx context.Context, sess *api.Session, cfg compaction.CompactionConfig) string {
	recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
	provider, model := m.Model(ctx, sess)
	return fmt.Sprintf("recall=%t|provider=%s|model=%s|window=%d|hard=%d|target=%d",
		recall, provider, model, cfg.ModelContextWindow, cfg.HardCeilingTokens, cfg.TargetTokens)
}

func (m *Service) projectFromConsistentSnapshot(ctx context.Context, records *requestRecords, sess *api.Session, snap store.HistorySnapshot, cfg compaction.CompactionConfig, refresh bool) ([]api.Message, store.HistorySnapshot, continuityEvaluation, error) {
	authority := m.renderingAuthorityKey(ctx, sess, cfg)
	eval, err := records.continuity.evaluate(sess.ID, snap, authority, time.Now().UTC())
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, err
	}
	if eval.hadPrior && !eval.regressed && eval.decision.ReprojectCanonical {
		switch eval.decision.State {
		case HistoryContinuityLostBoundary, HistoryContinuityCoveredSourceChanged, HistoryContinuityUnprovable:
			records.cutoffs.sessions.Delete(sess.ID)
		case HistoryContinuityPureAppend,
			HistoryContinuityRetainedSourceChanged,
			HistoryContinuityGenerationChanged,
			HistoryContinuityRenderingAuthorityChanged:
			// Retain cutoffs; only boundary loss, covered-source change, or unprovable continuity invalidates them.
		}
	}
	if !snap.View.UsableBy(sess, snap.ViewCurrent) {
		if refresh && snap.View.UsableBy(sess, true) {
			m.Schedule(ctx, sess)
		}
		rows, advanced, schedule, err := projectCanonicalTail(ctx, &records.cutoffs, m.cutoffKey(ctx, sess, cfg, nil), m.recallAvailable, sess, snap, cfg)
		if refresh && schedule {
			m.Schedule(ctx, sess)
		}
		if err != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, err
		}
		if refresh && advanced {
			if rows, snap, eval, ok, err := m.reprojectAfterNecessaryCut(ctx, records, sess, cfg); err != nil || ok {
				return rows, snap, eval, err
			}
		}
		snap.View = nil
		snap.ViewCurrent = false
		return rows, snap, eval, nil
	}
	// Background publication may advance the caller's session snapshot.
	sess.CompactionGeneration = snap.View.Generation
	if restored, ok := restoreCanonicalTailFromCanonical(snap.View, snap.Canonical, snap.CurrentIntentRow, cfg); ok {
		return restored, snap, eval, nil
	}
	rows, advanced, schedule, err := projectViewTail(ctx, &records.cutoffs, m.cutoffKey(ctx, sess, cfg, snap.View), m.recallAvailable, sess, snap, cfg)
	if refresh && schedule {
		m.Schedule(ctx, sess)
	}
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, err
	}
	if refresh && advanced {
		if rows, snap, eval, ok, err := m.reprojectAfterNecessaryCut(ctx, records, sess, cfg); err != nil || ok {
			return rows, snap, eval, err
		}
	}
	return rows, snap, eval, nil
}

// reprojectAfterNecessaryCut adopts staged enrichment at a cutoff advance and,
// when one was promoted, projects again from a fresh snapshot.
func (m *Service) reprojectAfterNecessaryCut(ctx context.Context, records *requestRecords, sess *api.Session, cfg compaction.CompactionConfig) ([]api.Message, store.HistorySnapshot, continuityEvaluation, bool, error) {
	promoted, ok, err := m.enrichment.adopt(ctx, m.compactionStore, sess, enrichmentBoundaryNecessaryCut)
	if err != nil || !ok || promoted == nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	snap, err := m.compactionStore.ReadHistorySnapshot(ctx, sess.ID, canonicalTailBounds(cfg).maxRows)
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	rows, snap, eval, err := m.projectFromConsistentSnapshot(ctx, records, sess, snap, cfg, false)
	return rows, snap, eval, true, err
}

// projectViewTail applies held cutoffs to the canonical tail beyond a current
// view and reports whether a cutoff advanced and whether compaction is due.
func projectViewTail(ctx context.Context, cutoffs *cutoffTracker, key cutoffKey, recall func(context.Context, *api.Session) bool, sess *api.Session, snap store.HistorySnapshot, cfg compaction.CompactionConfig) ([]api.Message, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	view := snap.View
	canonical := snap.Canonical
	covered := viewEffectiveCoveredThrough(view, canonical)
	bounds := canonicalTailBounds(cfg)
	tail, truncated, limitDim := trimCanonicalTailWithLimit(canonical, bounds, viewTailStop(covered, activeTurnAllocation(cfg)))
	truncated = truncated || (snap.Truncated && len(tail) > 0 && tail[0].Ord > covered+1)
	tail, truncated, tailAdvanced := cutoffs.holdTail(key, sess.ID, tail, truncated, limitDim, bounds)
	oldest := int64(0)
	if len(tail) > 0 {
		oldest = tail[0].Ord
	}
	if _, ok := api.LastUserIntentMessage(tail); !ok && snap.CurrentIntentRow != nil && api.IsUserIntentMessage(*snap.CurrentIntentRow) {
		tail = messageview.PreserveRequestIntent(tail, []api.Message{*snap.CurrentIntentRow})
	}
	workStart, workAdvanced := cutoffs.holdWorkingSetWithAdvance(key, sess.ID, tail, activeTurnAllocation(cfg))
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
		notices, err := tailOmissionNotices(ctx, recall, sess, covered, oldest, retained)
		if err != nil {
			return nil, false, false, err
		}
		if len(notices) > 0 {
			return append(out, insertHistoryCoverageNotices(tail, notices, oldest)...), tailAdvanced || workAdvanced, true, nil
		}
	}
	return append(out, tail...), tailAdvanced || workAdvanced, false, nil
}

// projectCanonicalTail applies held cutoffs to the canonical tail when no
// current view covers it and reports whether a cutoff advanced and whether
// compaction is due.
func projectCanonicalTail(ctx context.Context, cutoffs *cutoffTracker, key cutoffKey, recall func(context.Context, *api.Session) bool, sess *api.Session, snap store.HistorySnapshot, cfg compaction.CompactionConfig) ([]api.Message, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	canonical, currentIntent, snapshotTruncated := snap.Canonical, snap.CurrentIntentRow, snap.Truncated
	bounds := canonicalTailBounds(cfg)
	history, truncated, limitDim := trimCanonicalTailWithLimit(canonical, bounds, nil)
	truncated = truncated || (snapshotTruncated && len(history) > 0 && history[0].Ord > 1)
	var tailAdvanced bool
	history, _, tailAdvanced = cutoffs.holdTail(key, sess.ID, history, truncated, limitDim, bounds)
	if len(history) == 0 {
		if snapshotTruncated && currentIntent != nil && api.IsUserIntentMessage(*currentIntent) {
			return []api.Message{*currentIntent}, tailAdvanced, true, nil
		}
		return history, tailAdvanced, false, nil
	}
	if history[0].Ord <= 1 {
		return history, tailAdvanced, false, nil
	}
	firstTailOrd := history[0].Ord
	if currentIntent != nil && api.IsUserIntentMessage(*currentIntent) {
		history = messageview.PreserveRequestIntent(history, []api.Message{*currentIntent})
	}
	notices, err := tailOmissionNotices(ctx, recall, sess, 0, firstTailOrd, history)
	if err != nil || len(notices) == 0 {
		return history, tailAdvanced, true, err
	}
	return insertHistoryCoverageNotices(history, notices, firstTailOrd), tailAdvanced, true, nil
}
