package history

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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

// continuityTracker retains per-session authoritative digests (never prompt
// text) and pending scoped continuity receipts for the next request fit.
type continuityTracker struct {
	mu       sync.Mutex
	sessions scopedstore.LRU[sessionContinuityState]
}

func (c *continuityTracker) evaluateAndStore(
	sessionID string,
	snap store.HistorySnapshot,
	renderingAuthority string,
	now time.Time,
) (HistoryContinuityDecision, bool, error) {
	nextSnap, err := SnapshotFromHistorySnapshot(snap, renderingAuthority, now)
	if err != nil {
		return HistoryContinuityDecision{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, hadPrior := c.sessions.Load(sessionID)
	var dec HistoryContinuityDecision
	if hadPrior {
		dec, err = ValidateHistoryContinuityFromSnapshot(&prev.prior, snap, renderingAuthority, now, 0)
		if err != nil {
			return HistoryContinuityDecision{}, false, err
		}
	}
	state := sessionContinuityState{
		prior:        nextSnap,
		lastDecision: dec,
		hasDecision:  hadPrior,
	}
	if hadPrior && len(dec.Receipts) > 0 {
		state.pendingReceipts = append(slices.Clone(prev.pendingReceipts), dec.Receipts...)
	} else if len(prev.pendingReceipts) > 0 {
		state.pendingReceipts = slices.Clone(prev.pendingReceipts)
	}
	c.sessions.Store(sessionID, state)
	return dec, hadPrior, nil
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

func (c *continuityTracker) forget(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions.Delete(sessionID)
}

func (m *Service) readHistorySnapshot(ctx context.Context, sess *api.Session) (store.HistorySnapshot, bool, error) {
	reader, ok := m.compactionStore.(store.HistorySnapshotReader)
	if !ok {
		return store.HistorySnapshot{}, false, nil
	}
	if _, isSQLTranscript := m.transcriptStore.(store.TranscriptRepository); !isSQLTranscript {
		return store.HistorySnapshot{}, false, nil
	}
	snap, err := reader.ReadHistorySnapshot(ctx, sess.ID)
	if err != nil {
		return store.HistorySnapshot{}, false, err
	}
	return snap, true, nil
}

func (m *Service) renderingAuthorityKey(ctx context.Context, sess *api.Session, cfg compaction.CompactionConfig) string {
	recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
	provider, model := m.Model(ctx, sess)
	return fmt.Sprintf("recall=%t|provider=%s|model=%s|window=%d|hard=%d|target=%d",
		recall, provider, model, cfg.ModelContextWindow, cfg.HardCeilingTokens, cfg.TargetTokens)
}

func (m *Service) projectFromConsistentSnapshot(
	ctx context.Context,
	sess *api.Session,
	snap store.HistorySnapshot,
	refresh bool,
) ([]api.Message, store.HistorySnapshot, bool, error) {
	cfg := m.compactionConfig(ctx, sess)
	authority := m.renderingAuthorityKey(ctx, sess, cfg)
	dec, hadPrior, err := m.continuity.evaluateAndStore(sess.ID, snap, authority, time.Now().UTC())
	if err != nil {
		return nil, store.HistorySnapshot{}, false, err
	}
	if hadPrior && dec.ReprojectCanonical {
		switch dec.State {
		case HistoryContinuityLostBoundary, HistoryContinuityCoveredSourceChanged, HistoryContinuityUnprovable:
			m.cutoffs.sessions.Delete(sess.ID)
		}
	}
	if snap.View == nil || snap.View.Generation < sess.CompactionGeneration {
		rows, err := m.loadBoundedCanonicalFromSlice(ctx, sess, snap.Canonical, cfg, refresh)
		snap.View = nil
		snap.ViewCurrent = false
		return rows, snap, true, err
	}
	if !snap.ViewCurrent {
		if refresh {
			m.Schedule(ctx, sess)
		}
		rows, err := m.loadBoundedCanonicalFromSlice(ctx, sess, snap.Canonical, cfg, refresh)
		snap.View = nil
		snap.ViewCurrent = false
		return rows, snap, true, err
	}
	// Background publication may advance the caller's session snapshot.
	sess.CompactionGeneration = snap.View.Generation
	if restored, ok, err := m.restoreCanonicalTailFromCanonical(ctx, sess, snap.View, snap.Canonical, cfg); err != nil {
		return nil, store.HistorySnapshot{}, false, err
	} else if ok {
		return restored, snap, true, nil
	}
	rows, err := m.loadViewHistoryFromSnapshot(ctx, sess, snap.View, snap.Canonical, cfg, refresh)
	return rows, snap, true, err
}

func (m *Service) loadViewHistoryFromSnapshot(
	ctx context.Context,
	sess *api.Session,
	view *store.CompactionView,
	canonical []api.Message,
	cfg compaction.CompactionConfig,
	refresh bool,
) ([]api.Message, error) {
	covered := view.CoveredThroughOrd
	bounds := canonicalTailBounds(cfg)
	tail, truncated := trimCanonicalTail(canonical, bounds, viewTailStop(covered, activeTurnAllocation(cfg)))
	tail, truncated = m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, truncated, bounds)
	oldest := int64(0)
	if len(tail) > 0 {
		oldest = tail[0].Ord
	}
	if _, ok := api.LastUserIntentMessage(tail); !ok {
		var err error
		if tail, err = withCurrentRequest(ctx, m.sessionStore, m.transcriptStore, sess, tail); err != nil {
			return nil, err
		}
	}
	splice := planViewSplice(tail, view, m.cutoffs.holdWorkingSet(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, activeTurnAllocation(cfg)))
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
		canonRow, err := m.transcriptStore.GetMessage(ctx, sess.ID, row.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, canonRow)
	}
	if truncated {
		notice, err := tailOmissionNotice(ctx, m.recallAvailable, sess, covered, oldest, tail)
		if err != nil {
			return nil, err
		}
		if notice != nil {
			if refresh {
				m.Schedule(ctx, sess)
			}
			out = append(out, *notice)
		}
	}
	return append(out, tail...), nil
}

func (m *Service) loadBoundedCanonicalFromSlice(
	ctx context.Context,
	sess *api.Session,
	canonical []api.Message,
	cfg compaction.CompactionConfig,
	refresh bool,
) ([]api.Message, error) {
	bounds := canonicalTailBounds(cfg)
	history, truncated := trimCanonicalTail(canonical, bounds, nil)
	history, _ = m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, nil), sess.ID, history, truncated, bounds)
	if len(history) == 0 || history[0].Ord <= 1 {
		return history, nil
	}
	firstTailOrd := history[0].Ord
	var err error
	history, err = withCurrentRequest(ctx, m.sessionStore, m.transcriptStore, sess, history)
	if err != nil {
		return nil, err
	}
	if refresh {
		m.Schedule(ctx, sess)
	}
	notice, err := tailOmissionNotice(ctx, m.recallAvailable, sess, 0, firstTailOrd, history)
	if err != nil || notice == nil {
		return history, err
	}
	return append([]api.Message{*notice}, history...), nil
}
