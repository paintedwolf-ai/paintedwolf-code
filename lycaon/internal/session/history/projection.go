package history

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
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
	rows, snap, eval, err := m.projectSnapshot(ctx, sess, false)
	if err != nil {
		return nil, err
	}
	out := m.applyViewWithSnapshot(ctx, sess, rows, snap.View, snap.ViewCurrent, false)
	m.continuity.commit(sess.ID, eval)
	return out, nil
}

func (m *Service) project(ctx context.Context, sess *api.Session, refresh bool) ([]api.Message, error) {
	rows, _, eval, err := m.projectSnapshot(ctx, sess, refresh)
	if err != nil {
		return nil, err
	}
	m.continuity.commit(sess.ID, eval)
	return rows, nil
}

func (m *Service) projectSnapshot(ctx context.Context, sess *api.Session, refresh bool) ([]api.Message, store.HistorySnapshot, continuityEvaluation, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) || sess == nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, fmt.Errorf("session store and session are required")
	}
	if refresh && !m.cutoffs.hasSession(sess.ID) {
		if _, _, err := m.enrichment.adopt(ctx, m.compactionStore, sess, enrichmentBoundaryColdOpen); err != nil {
			return nil, store.HistorySnapshot{}, continuityEvaluation{}, err
		}
	}
	cfg := m.compactionConfig(ctx, sess)
	bounds := canonicalTailBounds(cfg)
	snap, err := m.compactionStore.ReadHistorySnapshot(ctx, sess.ID, bounds.maxRows)
	if err != nil {
		return nil, store.HistorySnapshot{}, continuityEvaluation{}, err
	}
	return m.projectFromConsistentSnapshot(ctx, sess, snap, cfg, refresh)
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
	return m.applyView(ctx, sess, history, false)
}

func (m *Service) applyView(ctx context.Context, sess *api.Session, history []api.Message, preview bool) []api.Message {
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
	return m.applyViewWithSnapshot(ctx, sess, history, view, true, preview)
}

type appliedViewResult struct {
	messages      []api.Message
	view          *store.CompactionView
	tail          cutoffMark
	tailDim       string
	work          cutoffMark
	workDim       string
	shortenedOrds []int64
}

func (m *Service) applyViewWithSnapshot(ctx context.Context, sess *api.Session, history []api.Message, view *store.CompactionView, viewCurrent, preview bool) []api.Message {
	if !viewCurrent {
		return history
	}
	return m.applyViewForRequest(ctx, sess, history, view, preview).messages
}

func (m *Service) applyViewForRequest(ctx context.Context, sess *api.Session, history []api.Message, view *store.CompactionView, preview bool) appliedViewResult {
	if m == nil || sess == nil || view == nil || view.Generation < sess.CompactionGeneration {
		return appliedViewResult{messages: history}
	}
	origGen := sess.CompactionGeneration
	if !preview {
		sess.CompactionGeneration = view.Generation
	}
	cfg := m.compactionConfig(ctx, sess)
	if restored, tailMark, tailDim, shortened, ok := m.applyRestoredReceiverView(ctx, sess, view, history, cfg, preview); ok {
		return appliedViewResult{messages: restored, view: view, tail: tailMark, tailDim: tailDim, shortenedOrds: shortened}
	}
	recall := effectiveRecallAvailable(ctx, m.recallAvailable, sess)
	continuationText := ""
	if view.Continuation != nil {
		record := messageview.CloneContinuation(view.Continuation)
		record.Window = cfg.ModelContextWindow
		record.Receiver = sess.Model
		text, renderErr := compaction.RenderContinuation(ctx, record, recall, 0)
		if renderErr != nil {
			if !preview {
				sess.CompactionGeneration = origGen
			}
			return appliedViewResult{messages: history}
		}
		continuationText = text
	}
	key := m.cutoffKey(ctx, sess, cfg, view)
	alloc := activeTurnAllocation(cfg)
	var workStart int64
	var workMark cutoffMark
	var workDim string
	if preview {
		workStart, workMark, workDim = m.cutoffs.peekWorkingSetMark(key, sess.ID, history, alloc)
	} else {
		workStart, workMark, workDim, _ = m.cutoffs.holdWorkingSetMark(key, sess.ID, history, alloc)
	}
	out, shortened, err := spliceView(ctx, history, view, continuationText, workStart, m.recallAvailable != nil && m.recallAvailable(ctx, sess))
	if err != nil {
		if !preview {
			sess.CompactionGeneration = origGen
		}
		return appliedViewResult{messages: history}
	}
	return appliedViewResult{messages: out, view: view, work: workMark, workDim: workDim, shortenedOrds: shortened}
}

// spliceView composes the persisted view with canonical rows beyond its
// replaced range, keeping the request intent and coverage notices in place.
// It also returns the sorted canonical ordinals taken from view in shortened
// form so cutoff transition receipts can authorize only those in-place changes.
func spliceView(ctx context.Context, history []api.Message, view *store.CompactionView, continuationText string, workStart int64, recall bool) ([]api.Message, []int64, error) {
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
	var shortenedOrds []int64
	for _, msg := range view.Messages {
		if viewBounds.maxOrdFor(msg) > splice.replacedThrough || splice.intentIdx >= 0 && msg.Ord == splice.intentOrd {
			continue
		}
		if canonical, ok := byID[msg.ID]; ok {
			msg = rehydrateViewMessage(msg, canonical)
		}
		if msg.Ord > 0 && msg.CompactedChunk != nil {
			shortenedOrds = append(shortenedOrds, msg.Ord)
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
			if msg.Ord > 0 {
				shortenedOrds = append(shortenedOrds, msg.Ord)
			}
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
			return nil, nil, noticeErr
		}
		if len(postNotices) > 0 {
			fallbackOrd := int64(0)
			for i, msg := range history {
				if messageview.IsHistoryCoverageNotice(msg) {
					if _, _, ok := coverageNoticeInterval(msg); !ok {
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
	if len(shortenedOrds) > 0 {
		slices.Sort(shortenedOrds)
		shortenedOrds = slices.Compact(shortenedOrds)
	}
	return api.FilterPromptHistory(combined), shortenedOrds, nil
}

// rehydrateViewMessage reconciles a persisted compaction-view row with its
// live canonical counterpart. Uncompacted rows keep canonical content and any
// already-applied transcript projection state (such as ModelProjected) so
// moving a row across the working-set splice boundary never alters its wire
// digest; compacted chunks restore canonical metadata via rehydration.
func rehydrateViewMessage(viewMsg, canonical api.Message) api.Message {
	if viewMsg.CompactedChunk == nil && !messageview.IsCompactionSummary(viewMsg.ContentParts) {
		msg := canonical
		if viewMsg.ContextPinned {
			msg.ContextPinned = true
		}
		if viewMsg.CompactionCheckpoint {
			msg.CompactionCheckpoint = true
		}
		if viewMsg.PromptCacheBreakpoint != "" && msg.PromptCacheBreakpoint == "" {
			msg.PromptCacheBreakpoint = viewMsg.PromptCacheBreakpoint
		}
		return msg
	}
	return api.RehydrateTranscriptProjectionFields(viewMsg, canonical)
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
