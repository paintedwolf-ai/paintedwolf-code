package history

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

const historyCoverageNoticeID = messageview.HistoryCoverageNoticeID

// Load projects the history of the session's next request. It uses a bounded tail
// when a projection cannot cover the live suffix.
func (m *Service) Load(ctx context.Context, sess *api.Session) ([]api.Message, error) {
	if !m.ready() || sess == nil {
		return nil, fmt.Errorf("session store and session are required")
	}
	if !m.cutoffs.hasSession(sess.ID) {
		if _, _, err := m.enrichment.adopt(ctx, m.compactionStore, sess, enrichmentBoundaryColdOpen); err != nil {
			return nil, err
		}
	}
	rows, _, err := m.projectSnapshot(ctx, &m.requestRecords, sess, true, false)
	return rows, err
}

// Project reads the history a request would carry. It sends none, so it changes
// neither the supplied session nor the record of what requests carried.
func (m *Service) Project(ctx context.Context, sess *api.Session) ([]api.Message, error) {
	if !m.ready() || sess == nil {
		return nil, fmt.Errorf("session store and session are required")
	}
	look := *sess
	records := m.copyFor(sess.ID)
	rows, view, err := m.projectSnapshot(ctx, records, &look, false, false)
	if err != nil {
		return nil, err
	}
	out, applied, err := m.applyViewWithSnapshot(ctx, records, &look, rows, view)
	if err == nil && !applied && view != nil {
		out, _, err = m.projectSnapshot(ctx, records, &look, false, true)
	}
	return out, err
}

func (m *Service) ready() bool {
	return m != nil && m.sessionStore != nil && m.transcriptStore != nil && m.compactionStore != nil
}

// projectSnapshot projects one consistent snapshot and returns the view its rows
// continue. canonical leaves out the published view.
func (m *Service) projectSnapshot(ctx context.Context, records *requestRecords, sess *api.Session, refresh, canonical bool) ([]api.Message, *store.CompactionView, error) {
	cfg := m.compactionConfig(ctx, sess)
	snap, err := m.compactionStore.ReadHistorySnapshot(ctx, sess.ID, canonicalTailBounds(cfg).maxRows)
	if err != nil {
		return nil, nil, err
	}
	if canonical {
		snap.View, snap.ViewCurrent = nil, false
	}
	rows, snap, eval, err := m.projectFromConsistentSnapshot(ctx, records, sess, snap, cfg, refresh)
	if err != nil {
		return nil, nil, err
	}
	records.continuity.commit(sess.ID, eval)
	return rows, snap.View, nil
}

// Fit assembles prompt history and schedules durable compaction.
func (m *Service) Fit(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string) ([]api.Message, compaction.CompactionReport, error) {
	assembled, report, err := m.Assemble(ctx, sess, history, surfaceID)
	if err != nil {
		return nil, compaction.CompactionReport{}, err
	}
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

// ApplyView joins the published view with the rows beyond it, for the session's
// next request.
func (m *Service) ApplyView(ctx context.Context, sess *api.Session, history []api.Message) ([]api.Message, error) {
	return m.applyView(ctx, &m.requestRecords, sess, history)
}

func (m *Service) applyView(ctx context.Context, records *requestRecords, sess *api.Session, history []api.Message) ([]api.Message, error) {
	view, err := m.requestView(ctx, sess)
	if err != nil {
		return nil, err
	}
	rows, _, err := m.applyViewWithSnapshot(ctx, records, sess, history, view)
	return rows, err
}

// applyViewWithSnapshot joins a usable view with the rows beyond it. A view that
// cannot be rendered is not applied: the rows come back as they are.
func (m *Service) applyViewWithSnapshot(ctx context.Context, records *requestRecords, sess *api.Session, history []api.Message, view *store.CompactionView) (rows []api.Message, applied bool, err error) {
	if m == nil || sess == nil || view == nil {
		return history, false, nil
	}
	origGen := sess.CompactionGeneration
	sess.CompactionGeneration = view.Generation
	defer func() {
		if !applied {
			sess.CompactionGeneration = origGen
		}
	}()
	cfg := m.compactionConfig(ctx, sess)
	restored, ok, err := m.applyRestoredReceiverView(ctx, records, sess, view, history, cfg)
	if err != nil || ok {
		return restored, ok, err
	}
	recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
	continuationText := ""
	if view.Continuation != nil {
		record := messageview.CloneContinuation(view.Continuation)
		record.Window = cfg.ModelContextWindow
		record.Receiver = sess.Model
		if continuationText, err = compaction.RenderContinuation(ctx, record, recall, 0); err != nil {
			return m.withoutView(ctx, sess, view, history, err)
		}
	}
	key := m.cutoffKey(ctx, sess, cfg, view)
	workStart := records.cutoffs.holdWorkingSet(key, sess.ID, history, activeTurnAllocation(cfg))
	out, err := spliceView(ctx, history, view, continuationText, workStart, m.recallAvailable != nil && m.recallAvailable(ctx, sess))
	if err != nil {
		return m.withoutView(ctx, sess, view, history, err)
	}
	return out, true, nil
}

func (m *Service) withoutView(ctx context.Context, sess *api.Session, view *store.CompactionView, history []api.Message, cause error) ([]api.Message, bool, error) {
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	slog.WarnContext(ctx, "compaction view not rendered", "session_id", sess.ID, "generation", view.Generation, "err", cause)
	return history, false, nil
}

// spliceView composes the persisted view with canonical rows beyond its
// replaced range, keeping the request intent and coverage notices in place.
func spliceView(ctx context.Context, history []api.Message, view *store.CompactionView, continuationText string, workStart int64, recall bool) ([]api.Message, error) {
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
	splice := planViewSplice(history, view, workStart)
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
		if msg.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(msg) {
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
		postNotices, noticeErr := postViewOmissionNotices(ctx, recall, notices, effectiveCovered, combined)
		if noticeErr != nil {
			return nil, noticeErr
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
	return api.FilterPromptHistory(combined), nil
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
