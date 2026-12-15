package history

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

const historyCoverageNoticeID = messageview.HistoryCoverageNoticeID

// Load uses a bounded tail when a projection cannot cover the live suffix.
func (m *Service) Load(ctx context.Context, sess *api.Session) ([]api.Message, error) {
	return m.project(ctx, sess, true)
}

// Project reads history without scheduling compaction or changing the supplied session.
func (m *Service) Project(ctx context.Context, sess *api.Session) ([]api.Message, error) {
	if sess != nil {
		copy := *sess
		sess = &copy
	}
	rows, snap, eval, hasSnap, err := projectSnapshot(ctx, m, sess, false)
	if err != nil {
		return nil, err
	}
	if hasSnap {
		out := applyViewWithSnapshot(ctx, m, sess, rows, snap.View, snap.ViewCurrent)
		m.continuity.commit(sess.ID, eval)
		return out, nil
	}
	return m.ApplyView(ctx, sess, rows), nil
}

func (m *Service) project(ctx context.Context, sess *api.Session, refresh bool) ([]api.Message, error) {
	rows, _, eval, hasSnap, err := projectSnapshot(ctx, m, sess, refresh)
	if err != nil {
		return nil, err
	}
	if hasSnap {
		m.continuity.commit(sess.ID, eval)
	}
	return rows, nil
}

func projectSnapshot(ctx context.Context, m *Service, sess *api.Session, refresh bool) ([]api.Message, store.HistorySnapshot, continuityEvaluation, bool, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) || sess == nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, fmt.Errorf("session store and session are required")
	}
	if refresh && !m.cutoffs.hasSession(sess.ID) {
		if _, _, err := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryColdOpen); err != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
		}
	}
	cfg := m.compactionConfig(ctx, sess)
	bounds := canonicalTailBounds(cfg)
	snap, hasSnap, err := readHistorySnapshot(ctx, m, sess, bounds.maxRows)
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, false, err
	}
	if hasSnap {
		return projectFromConsistentSnapshot(ctx, m, sess, snap, cfg, refresh)
	}
	rows, err := projectFallbackRevalidated(ctx, m, sess, refresh)
	return rows, store.HistorySnapshot{}, continuityEvaluation{}, false, err
}

func projectFallbackRevalidated(ctx context.Context, m *Service, sess *api.Session, refresh bool) ([]api.Message, error) {
	view, ok, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	if !ok || view.Generation < sess.CompactionGeneration {
		return m.loadBoundedCanonicalPromptHistory(ctx, sess, refresh)
	}
	current, err := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err != nil {
		return nil, err
	}
	if !current {
		if refresh {
			m.Schedule(ctx, sess)
		}
		return m.loadBoundedCanonicalPromptHistory(ctx, sess, refresh)
	}
	// Background publication may advance the caller's session snapshot.
	sess.CompactionGeneration = view.Generation
	cfg := m.compactionConfig(ctx, sess)
	if restored, ok, err := m.restoreCanonicalTail(ctx, sess, view, cfg); err != nil {
		return nil, err
	} else if ok {
		return restored, nil
	}
	rows, err := m.loadViewHistory(ctx, sess, view, cfg, refresh)
	if err != nil {
		return nil, err
	}
	// Bounded revalidation: if a concurrent edit invalidated the view while
	// reading the tail, fall back immediately to canonical history.
	stillCurrent, err := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err != nil {
		return nil, err
	}
	if !stillCurrent {
		if refresh {
			m.Schedule(ctx, sess)
		}
		return m.loadBoundedCanonicalPromptHistory(ctx, sess, refresh)
	}
	return rows, nil
}

// loadViewHistory reads the canonical rows a valid view does not replace, plus
// the canonical copies of its retained assistant rows for replay fields. Those
// copies sit before the opener: the rows after it are the contiguous working tail.
func (m *Service) loadViewHistory(ctx context.Context, sess *api.Session, view *store.CompactionView, cfg compaction.CompactionConfig, refresh bool) ([]api.Message, error) {
	covered := viewEffectiveCoveredThrough(view, nil)
	bounds := canonicalTailBounds(cfg)
	tail, truncated, limitDim, err := m.readCanonicalTailWithLimit(ctx, sess.ID, bounds, viewTailStop(covered, activeTurnAllocation(cfg)))
	if err != nil {
		return nil, err
	}
	tail, truncated, tailAdvanced := m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, truncated, limitDim, bounds)
	oldest := int64(0)
	if len(tail) > 0 {
		oldest = tail[0].Ord
	}
	if _, ok := api.LastUserIntentMessage(tail); !ok {
		if tail, err = withCurrentRequest(ctx, m.sessionStore, m.transcriptStore, sess, tail); err != nil {
			return nil, err
		}
	}
	workStart, workAdvanced := m.cutoffs.holdWorkingSetWithAdvance(m.cutoffKey(ctx, sess, cfg, view), sess.ID, tail, activeTurnAllocation(cfg))
	if refresh && (tailAdvanced || workAdvanced) {
		promoted, ok, adoptErr := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryNecessaryCut)
		if adoptErr != nil {
			return nil, adoptErr
		}
		if ok && promoted != nil {
			if restored, restoredOK, restErr := m.restoreCanonicalTail(ctx, sess, promoted, cfg); restErr != nil {
				return nil, restErr
			} else if restoredOK {
				return restored, nil
			}
			// Recompute tail, working set, and splice coherently from the promoted view.
			return m.loadViewHistory(ctx, sess, promoted, cfg, false)
		}
	}
	splice := planViewSplice(tail, view, workStart)
	viewBounds := indexDraftExchanges(view.Messages)
	var out []api.Message
	for _, row := range view.Messages {
		if row.Ord <= 0 || row.Role != api.MessageRoleAssistant || row.CompactedChunk != nil || viewBounds.maxOrdFor(row) > splice.replacedThrough {
			continue
		}
		canonical, err := m.transcriptStore.GetMessage(ctx, sess.ID, row.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, canonical)
	}
	if truncated {
		retained := make([]api.Message, 0, len(out)+len(tail))
		retained = append(retained, out...)
		retained = append(retained, tail...)
		notices, err := tailOmissionNotices(ctx, m.recallAvailable, sess, covered, oldest, retained)
		if err != nil {
			return nil, err
		}
		if len(notices) > 0 {
			if refresh {
				m.Schedule(ctx, sess)
			}
			return append(out, insertHistoryCoverageNotices(tail, notices, oldest)...), nil
		}
	}
	return append(out, tail...), nil
}

func (m *Service) loadBoundedCanonicalPromptHistory(ctx context.Context, sess *api.Session, refresh bool) ([]api.Message, error) {
	cfg := m.compactionConfig(ctx, sess)
	bounds := canonicalTailBounds(cfg)
	history, truncated, limitDim, err := m.readCanonicalTailWithLimit(ctx, sess.ID, bounds, nil)
	if err != nil {
		return nil, err
	}
	var tailAdvanced bool
	history, _, tailAdvanced = m.cutoffs.holdTail(m.cutoffKey(ctx, sess, cfg, nil), sess.ID, history, truncated, limitDim, bounds)
	if refresh && tailAdvanced {
		promoted, ok, adoptErr := adoptPendingEnrichment(ctx, m, sess, enrichmentBoundaryNecessaryCut)
		if adoptErr != nil {
			return nil, adoptErr
		}
		if ok && promoted != nil {
			if restored, restoredOK, restErr := m.restoreCanonicalTail(ctx, sess, promoted, cfg); restErr != nil {
				return nil, restErr
			} else if restoredOK {
				return restored, nil
			}
			return m.loadViewHistory(ctx, sess, promoted, cfg, false)
		}
	}
	if len(history) == 0 || history[0].Ord <= 1 {
		return history, nil
	}
	firstTailOrd := history[0].Ord
	history, err = withCurrentRequest(ctx, m.sessionStore, m.transcriptStore, sess, history)
	if err != nil {
		return nil, err
	}
	if refresh {
		m.Schedule(ctx, sess)
	}
	notices, err := tailOmissionNotices(ctx, m.recallAvailable, sess, 0, firstTailOrd, history)
	if err != nil || len(notices) == 0 {
		return history, err
	}
	return insertHistoryCoverageNotices(history, notices, firstTailOrd), nil
}

// Fit assembles prompt history and schedules durable compaction.
func (m *Service) Fit(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string) ([]api.Message, compaction.CompactionReport, error) {
	assembled, report := m.Assemble(ctx, sess, history, surfaceID)
	if m.Compactor != nil {
		cfg := m.compactionConfig(ctx, sess)
		// Per-call fitting does not lower the durable retry threshold.
		est := m.BudgetTokens(ctx, sess, report.TokensBefore)
		if est >= cfg.HardCeilingTokens {
			m.Schedule(ctx, sess)
		} else if compaction.ShouldCompactSession(est, cfg.ModelContextWindow, cfg) {
			m.Schedule(ctx, sess)
		}
	}
	return assembled, report.CompactionReport(), nil
}

// ApplyView appends rows beyond the view's ordinal watermark.
func (m *Service) ApplyView(ctx context.Context, sess *api.Session, history []api.Message) []api.Message {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) || sess == nil {
		return history
	}
	view, ok, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil || !ok || view.Generation < sess.CompactionGeneration {
		return history
	}
	current, currentErr := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if currentErr != nil || !current {
		return history
	}
	return applyViewWithSnapshot(ctx, m, sess, history, view, true)
}

func applyViewWithSnapshot(ctx context.Context, m *Service, sess *api.Session, history []api.Message, view *store.CompactionView, viewCurrent bool) []api.Message {
	if m == nil || sess == nil || view == nil || !viewCurrent || view.Generation < sess.CompactionGeneration {
		return history
	}
	origGen := sess.CompactionGeneration
	sess.CompactionGeneration = view.Generation
	cfg := m.compactionConfig(ctx, sess)
	if restored, ok := m.applyRestoredReceiverView(ctx, sess, view, history, cfg); ok {
		return restored
	}
	continuationText := ""
	if view.Continuation != nil {
		record := messageview.CloneContinuation(view.Continuation)
		record.Window = cfg.ModelContextWindow
		record.Receiver = sess.Model
		recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
		text, renderErr := compaction.RenderContinuation(ctx, record, recall, 0)
		if renderErr != nil {
			sess.CompactionGeneration = origGen
			return history
		}
		continuationText = text
	}
	byID := make(map[string]api.Message, len(history))
	for _, msg := range history {
		byID[msg.ID] = msg
	}
	viewByID := make(map[string]api.Message, len(view.Messages))
	for _, msg := range view.Messages {
		if msg.ID != "" {
			viewByID[msg.ID] = msg
		}
	}
	splice := planViewSplice(history, view, m.cutoffs.holdWorkingSet(m.cutoffKey(ctx, sess, cfg, view), sess.ID, history, activeTurnAllocation(cfg)))
	bounds := indexDraftExchanges(history)
	viewBounds := indexDraftExchanges(view.Messages)
	var head, older, within []api.Message
	for _, msg := range view.Messages {
		if viewBounds.maxOrdFor(msg) > splice.replacedThrough || splice.intentIdx >= 0 && msg.Ord == splice.intentOrd {
			continue
		}
		if canonical, ok := byID[msg.ID]; ok {
			// Canonical rows restore fields excluded from prompt projections.
			msg = api.RehydrateTranscriptProjectionFields(msg, canonical)
		}
		if continuationText != "" && messageview.IsCompactionSummary(msg.ContentParts) {
			msg.Content = continuationText
			msg.ContentParts = append([]api.MessageContentPart(nil), msg.ContentParts...)
			msg.ContentParts[0].Content = continuationText
		}
		switch {
		case msg.Ord <= 0:
			head = append(head, msg)
		case splice.intentIdx < 0 || msg.Ord < splice.intentOrd:
			older = append(older, msg)
		default:
			within = append(within, msg)
		}
	}
	var beforeIntent, tail, notices []api.Message
	seenNotice := make(map[string]bool)
	for i, msg := range history {
		if messageview.IsHistoryCoverageNotice(msg) {
			if !seenNotice[msg.ID] {
				seenNotice[msg.ID] = true
				notices = append(notices, msg)
			}
			continue
		}
		if i == splice.intentIdx || isCompactionHeadRow(msg, viewByID) {
			continue
		}
		if msg.Ord > 0 && bounds.maxOrdFor(msg) <= splice.replacedThrough {
			continue
		}
		if viewMsg, ok := viewByID[msg.ID]; ok && viewMsg.CompactedChunk != nil {
			msg = api.RehydrateTranscriptProjectionFields(viewMsg, msg)
		}
		if splice.intentIdx >= 0 && (msg.Ord > 0 && msg.Ord < splice.intentOrd || msg.Ord <= 0 && i < splice.intentIdx) {
			beforeIntent = append(beforeIntent, msg)
		} else {
			tail = append(tail, msg)
		}
	}
	out := make([]api.Message, 0, len(view.Messages)+len(history)+1)
	if splice.openerFirst {
		out = append(append(append(out, older...), beforeIntent...), history[splice.intentIdx])
		out = append(out, head...)
	} else {
		out = append(append(append(out, head...), older...), beforeIntent...)
		if splice.intentIdx >= 0 {
			out = append(out, history[splice.intentIdx])
		}
	}
	combined := append(append(out, within...), tail...)
	if len(notices) > 0 {
		effectiveCovered := viewEffectiveCoveredThrough(view, history)
		recall := m.recallAvailable != nil && m.recallAvailable(ctx, sess)
		postNotices, noticeErr := postViewOmissionNotices(ctx, recall, notices, effectiveCovered, combined)
		if noticeErr != nil {
			sess.CompactionGeneration = origGen
			return history
		}
		if len(postNotices) > 0 {
			fallbackOrd := int64(0)
			for i, msg := range history {
				if messageview.IsHistoryCoverageNotice(msg) {
					if _, _, ok := parseCoverageNoticeInterval(msg); !ok {
						for _, next := range history[i+1:] {
							if next.Ord > effectiveCovered {
								fallbackOrd = next.Ord
								break
							}
						}
						break
					}
				}
			}
			if fallbackOrd == 0 {
				for _, msg := range tail {
					if msg.Ord > 0 && (fallbackOrd == 0 || msg.Ord < fallbackOrd) {
						fallbackOrd = msg.Ord
					}
				}
			}
			combined = insertHistoryCoverageNotices(combined, postNotices, fallbackOrd)
		}
	}
	return api.FilterPromptHistory(combined)
}

// withCurrentRequest restores the active human opener when it predates the tail.
func withCurrentRequest(ctx context.Context, sessionStore Sessions, transcriptStore Transcript, sess *api.Session, tail []api.Message) ([]api.Message, error) {
	currentTurn := sess.CurrentTurn
	if currentTurn <= 0 {
		if latest, err := sessionStore.Get(ctx, sess.ID); err == nil && latest != nil {
			currentTurn = latest.CurrentTurn
		}
	}
	if currentTurn <= 0 {
		return tail, nil
	}
	turn, err := transcriptStore.ReadSourceTurn(ctx, sess.ID, currentTurn)
	if err != nil {
		return nil, err
	}
	if turn.OpeningMessageID == "" {
		return tail, nil
	}
	opener, err := transcriptStore.GetMessage(ctx, sess.ID, turn.OpeningMessageID)
	if err != nil {
		return nil, err
	}
	if opener.ID == "" || !api.IsUserIntentMessage(opener) {
		return tail, nil
	}
	return messageview.PreserveRequestIntent(tail, []api.Message{opener}), nil
}
