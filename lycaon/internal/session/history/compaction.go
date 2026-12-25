package history

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

const UncompactedLimit = 256

func (m *Service) Schedule(ctx context.Context, sess *api.Session) {
	if m == nil || sess == nil || m.Runner == nil || m.Compactor == nil {
		return
	}
	sessionID := sess.ID
	_ = m.Gate.WithSessionTreeAdmission(ctx, sessionID, func() error {
		m.Runner.Trigger(ctx, sessionID, func(bgCtx context.Context) {
			_ = m.Runner.Execute(bgCtx, sessionID, func(runCtx context.Context) error { m.runBackgroundCompaction(runCtx, sessionID); return nil })
		})
		return nil
	})
}

// runBackgroundCompaction writes durable views from canonical history.
func (m *Service) runBackgroundCompaction(ctx context.Context, sessionID string) {
	if m == nil || m.Compactor == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) {
		return
	}
	sc, ok := m.Compactor.(*compaction.SimpleCompactor)
	if !ok {
		return
	}
	// Later pages supersede earlier projections. Spend the synthesis budget
	// once, after the last baseline write.
	var synthesize func()
	for pass := 0; pass < 8 && ctx.Err() == nil; pass++ {
		hasMore, wrote, next := m.runBackgroundCompactionPage(ctx, sessionID, sc)
		synthesize = next
		if !hasMore || !wrote {
			break
		}
	}
	if synthesize != nil && ctx.Err() == nil {
		synthesize()
	}
}

func (m *Service) runBackgroundCompactionPage(ctx context.Context, sessionID string, sc *compaction.SimpleCompactor) (bool, bool, func()) {
	attempts := m.attemptControl()
	attempt, admitted := attempts.admit(ctx, sessionID, sc)
	if !admitted {
		return false, false, nil
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return false, false, nil
	}
	originals, coveredThroughOrd, coveredThroughID, sourceSeq, hasMore, err := m.loadCompactionPage(ctx, sess, false)
	if err != nil {
		return false, false, nil
	}
	if len(originals) == 0 {
		return false, false, func() { m.continueSynthesis(ctx, sc, sess) }
	}
	priorView, priorPending, priorOK, err := m.currentCompactionView(ctx, sess)
	if err != nil {
		return false, false, nil
	}
	info := m.sessionInfo(ctx, sess, originals)
	if priorOK {
		info.PriorContinuation = effectivePriorContinuation(priorView, priorPending)
	}
	sc = sc.WithConfig(m.compactionConfig(ctx, sess))
	base := api.DropDerivedMidTurnNotes(api.FilterPromptHistory(promptassembly.MarkContextPins(sess, originals, min(8192, max(256, sc.Config().HardCeilingTokens/5)))))
	ctxMsgs := compaction.ContextMessagesFromAPI(base)
	report := compaction.CompactionReport{TokensBefore: compaction.EstimateMessagesTokens(ctxMsgs)}

	// Baseline publication does not wait for optional provider work.
	baseline := sc.Baseline()
	working, chunks := baseline.CompactOversizedChunksOnly(ctx, info, ctxMsgs)
	report.ChunksCompacted = chunks
	changed := chunks > 0

	// Full summaries run only above the session watermark.
	cfg := sc.Config()
	bounds := canonicalTailBounds(cfg)
	budgetEst := m.BudgetTokens(ctx, sess, compaction.EstimateMessagesTokens(working))
	rowPressure := hasMore || len(working) > bounds.maxRows
	overBudget := compaction.ShouldCompactSession(budgetEst, cfg.ModelContextWindow, cfg)
	needed := overBudget || rowPressure
	var compactErr error
	if needed {
		maxTokens := cfg.TargetTokens
		if rowPressure && compaction.EstimateMessagesTokens(working) <= maxTokens {
			maxTokens = compaction.EstimateMessagesTokens(working) - 1
			if maxTokens < 1 {
				maxTokens = 1
			}
		}
		baselineInfo := info
		baselineInfo.Attempts = nil
		summarized, sessionReport, cerr := baseline.Compact(ctx, baselineInfo, working, maxTokens)
		report.Reason = sessionReport.Reason
		report.TargetTokens = sessionReport.TargetTokens
		if cerr != nil {
			slog.WarnContext(ctx, "background session compaction failed",
				"session_id", sessionID, "error", cerr)
			compactErr = cerr
		}
		if cerr == nil && (sessionReport.SessionCompacted || sessionReport.ChunksCompacted > 0) {
			working = summarized
			report.Continuation = sessionReport.Continuation
			report.SynthesisSources = sessionReport.SynthesisSources
			report.SessionCompacted = sessionReport.SessionCompacted
			report.ChunksCompacted += sessionReport.ChunksCompacted
			changed = true
		}
	}
	snapshot := store.CompactionView{
		Generation:        sess.CompactionGeneration,
		CoveredThroughOrd: coveredThroughOrd,
		CoveredThroughID:  coveredThroughID,
		SourceSeq:         sourceSeq,
		Continuation:      report.Continuation,
	}
	if changed {
		if ctx.Err() != nil {
			return false, false, nil
		}
		report.TokensAfter = compaction.EstimateMessagesTokens(working)
		if err := m.writeCompactionView(ctx, sess, originals, working, report, coveredThroughOrd, coveredThroughID, sourceSeq); err != nil {
			return false, false, nil
		}
		snapshot.Generation++
	} else {
		attempts.settlePage(ctx, sc, info, attempt, needed, report, compactErr, coveredThroughOrd)
	}
	return hasMore, changed, func() {
		if m.scheduleProjectionSynthesis(ctx, sc, info, originals, working, report, snapshot, attempt) {
			return
		}
		if info.PriorContinuation != nil {
			published := *sess
			published.CompactionGeneration = snapshot.Generation
			m.continueSynthesis(ctx, sc, &published)
		}
	}
}

// continueSynthesis gives an unfinished continuation one more bounded
// enrichment when the pass did not replace the continuation.
func (m *Service) continueSynthesis(ctx context.Context, sc *compaction.SimpleCompactor, sess *api.Session) {
	view, pending, ok, err := m.currentCompactionView(ctx, sess)
	if err != nil || !ok || view.Continuation == nil ||
		view.Continuation.Reason != messageview.ContinuationReasonReferencesOnly {
		return
	}
	// A rendered prefix can delay adoption beyond the next synthesis pass.
	snapshot := *view
	if pending != nil {
		snapshot.Continuation = pending.Continuation
		if snapshot.Continuation.Reason != messageview.ContinuationReasonReferencesOnly {
			return
		}
	}
	info := m.sessionInfo(ctx, sess, view.Messages)
	info.PriorContinuation = snapshot.Continuation
	m.continuationEnricher().schedule(ctx, sc.WithConfig(m.compactionConfig(ctx, sess)), info, nil, snapshot)
}

// currentCompactionView returns the active view when its generation matches
// sess and its covered source range is current, along with any matching valid
// staged enrichment that strictly advances its continuation.
func (m *Service) currentCompactionView(ctx context.Context, sess *api.Session) (*store.CompactionView, *store.PendingCompactionEnrichment, bool, error) {
	view, ok, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil || !ok || view == nil || view.Generation != sess.CompactionGeneration {
		return nil, nil, false, err
	}
	current, err := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err != nil || !current {
		return nil, nil, false, err
	}
	pending, staged, err := m.matchingPendingEnrichment(ctx, sess.ID, view)
	if err != nil {
		return nil, nil, false, err
	}
	if !staged {
		pending = nil
	}
	return view, pending, true, nil
}

func effectivePriorContinuation(view *store.CompactionView, pending *store.PendingCompactionEnrichment) *messageview.Continuation {
	if pending != nil && pending.Continuation != nil {
		return pending.Continuation
	}
	if view != nil {
		return view.Continuation
	}
	return nil
}

func (m *Service) matchingPendingEnrichment(ctx context.Context, sessionID string, view *store.CompactionView) (*store.PendingCompactionEnrichment, bool, error) {
	if view == nil || view.Continuation == nil {
		return nil, false, nil
	}
	pending, staged, err := m.compactionStore.GetPendingCompactionEnrichment(ctx, sessionID)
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

func compactionSummaryIndex(msgs []api.Message) int {
	for i := range msgs {
		if messageview.IsCompactionSummary(msgs[i].ContentParts) {
			return i
		}
	}
	return -1
}

func hasCompactionSummaryMessage(msgs []api.Message) bool {
	return compactionSummaryIndex(msgs) >= 0
}

// replaceCarriedCompactionSummary replaces the destination summary slot with
// pending's rendered summary only when that slot still holds prior's exact
// carried summary message, returning a detached message slice.
func replaceCarriedCompactionSummary(dst, prior, pending []api.Message) ([]api.Message, bool) {
	dstIdx := compactionSummaryIndex(dst)
	priorIdx := compactionSummaryIndex(prior)
	pendingIdx := compactionSummaryIndex(pending)
	if dstIdx < 0 || priorIdx < 0 || pendingIdx < 0 {
		return nil, false
	}
	if dst[dstIdx].ID != prior[priorIdx].ID || dst[dstIdx].Content != prior[priorIdx].Content {
		return nil, false
	}
	out := append([]api.Message(nil), dst...)
	out[dstIdx].Content = pending[pendingIdx].Content
	out[dstIdx].ContentParts = append([]api.MessageContentPart(nil), pending[pendingIdx].ContentParts...)
	return out, true
}

func (m *Service) loadCompactionPage(ctx context.Context, sess *api.Session, includeCoveredBase bool) ([]api.Message, int64, string, int64, bool, error) {
	var base []api.Message
	var coveredThroughOrd int64
	var coveredThroughID string
	var viewCheckOrd, viewCheckSeq int64
	var viewCheckID string
	repaired := false
	view, ok, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil {
		return nil, 0, "", 0, false, err
	}
	if ok && view.Generation == sess.CompactionGeneration {
		current, currentErr := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
		if currentErr != nil {
			return nil, 0, "", 0, false, currentErr
		}
		if current {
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
	}
	bounds := canonicalTailBounds(m.compactionConfig(ctx, sess))
	suffix, hasMore, err := m.readBoundedSuffix(ctx, sess.ID, coveredThroughOrd, bounds)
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
		suffix, hasMore, err = m.readBoundedSuffix(ctx, sess.ID, coveredThroughOrd, bounds)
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
		var stillInFlight bool
		suffix, hasMore, stillInFlight, err = completeFirstToolGroup(ctx, m.transcriptStore, sess.ID, suffix, missing, hasMore, bounds)
		if err != nil {
			return nil, 0, "", 0, false, err
		}
		if stillInFlight {
			return nil, 0, "", 0, false, nil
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
		current, err := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, viewCheckOrd, viewCheckID, viewCheckSeq)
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

// trimUnsettledCompactionSuffix stops before an in-flight assistant draft slot
// so settling that slot does not invalidate the newly published compaction view.
func trimUnsettledCompactionSuffix(suffix []api.Message) ([]api.Message, bool) {
	cut := len(suffix)
	for i := len(suffix) - 1; i >= 0; i-- {
		msg := suffix[i]
		if api.IsUserIntentMessage(msg) || msg.Role == api.MessageRoleTool {
			break
		}
		if msg.Role == api.MessageRoleAssistant {
			if msg.Visibility == api.MessageVisibilityInternal || msg.DraftStatus == api.DraftStatusLive {
				cut = i
				continue
			}
			break
		}
	}
	if cut < len(suffix) {
		return suffix[:cut], true
	}
	return suffix, false
}

// writeCompactionView stores a generation and its covered canonical messages.
func (m *Service) writeCompactionView(ctx context.Context, sess *api.Session, originals []api.Message, compact []compaction.ContextMessage, report compaction.CompactionReport, coveredThroughOrd int64, coveredThroughID string, sourceSeq int64) error {
	generation := sess.CompactionGeneration + 1
	view := store.CompactionView{
		Continuation:      report.Continuation,
		Generation:        generation,
		Messages:          compaction.ContextMessagesToAPI(compact, originals),
		CoveredThroughOrd: coveredThroughOrd,
		CoveredThroughID:  coveredThroughID,
		SourceSeq:         sourceSeq,
		TokensBefore:      report.TokensBefore,
		TokensAfter:       report.TokensAfter,
	}

	if view.Continuation == nil {
		prior, pending, ok, err := m.currentCompactionView(ctx, sess)
		if err != nil {
			return err
		}
		if ok {
			view.Continuation = prior.Continuation
			if pending != nil {
				if candidate, replaced := replaceCarriedCompactionSummary(view.Messages, prior.Messages, pending.Messages); replaced {
					fits, fitErr := compaction.ProjectionDoesNotGrow(m.sessionInfo(ctx, sess, originals), view.Messages, candidate)
					if fitErr != nil {
						return fitErr
					}
					if fits {
						view.Messages = candidate
						view.Continuation = pending.Continuation
						view.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(candidate))
					}
				}
			}
		}
	}

	if err := m.compactionStore.PutCompactionView(ctx, sess.ID, view); err != nil {
		return err
	}
	slog.DebugContext(ctx, "compaction generation applied", "session_id", sess.ID, "generation", generation,
		"chunks_compacted", report.ChunksCompacted, "session_compacted", report.SessionCompacted,
		"tokens_before", report.TokensBefore, "tokens_after", report.TokensAfter)
	return nil
}

// ScheduleChunks schedules background chunk compaction.
func (m *Service) ScheduleChunks(ctx context.Context, sess *api.Session) error {
	if m == nil || sess == nil {
		return nil
	}
	m.Schedule(ctx, sess)
	return nil
}

// Wait blocks until in-flight baseline compaction passes finish. Callers that
// require asynchronous continuation synthesis to settle use Runner.WaitContext.
func (m *Service) Wait() {
	if m != nil && m.Runner != nil {
		m.Runner.Wait()
	}
}

func (m *Service) sessionInfo(ctx context.Context, sess *api.Session, originals []api.Message) compaction.SessionInfo {
	projectDir, _ := m.Workspace.ActivePath(ctx, sess)
	info := compaction.SessionInfo{
		ID:                   sess.ID,
		AgentType:            sess.AgentType,
		ParentSessionID:      sess.ParentSessionID,
		ProjectID:            sess.ProjectID,
		ProjectDir:           projectDir,
		SettingsRoots:        m.Workspace.SettingsRoots(ctx, sess),
		HostDataDir:          project.HostDataDir(m.dataDir, sess.ProjectID),
		MaxToolSpillBytes:    m.Limits.Effective(ctx, sess).MaxToolSpillBytes,
		Posture:              sess.Posture,
		CompactionGeneration: sess.CompactionGeneration,
		RecallAvailable:      m.recallAvailable(ctx, sess),
		ChunkProjections:     m.compactionStore,
		Attempts:             m.compactionStore,
		Model:                sess.Model,
		ProviderID:           sess.ProviderID,
		WorkingSetStartOrd:   activeWorkingSetStart(originals, activeTurnAllocation(m.compactionConfig(ctx, sess)), m.cutoffs.heldWorkingSet(sess.ID)),
	}
	info.ReadSource = func(ctx context.Context, messageID string) (api.Message, bool, error) {
		row, err := m.transcriptStore.GetMessage(ctx, sess.ID, messageID)
		if errors.Is(err, store.ErrMessageNotFound) {
			return api.Message{}, false, nil
		}
		return row, err == nil, err
	}
	info.ReadSourcesAfter = func(ctx context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
		if limit <= 0 {
			limit = UncompactedLimit
		}
		page, err := m.transcriptStore.ReadMessageWindow(ctx, sess.ID, messageview.MessageWindow{
			After:    true,
			AfterOrd: afterOrd,
			Limit:    limit + 1,
		})
		if err != nil {
			return nil, 0, err
		}
		var out []api.Message
		for _, msg := range page {
			if msg.Ord > throughOrd {
				break
			}
			if len(out) >= limit {
				return out, msg.Ord, nil
			}
			out = append(out, msg)
		}
		return out, 0, nil
	}
	info.ProviderID, info.Model = m.Model(ctx, sess)
	info.ModelIDNamespace, info.ProviderNamespaceKnown = m.Limits.ProviderNamespace(info.ProviderID)
	if m.scratch != nil {
		areasFor := projectroot.MemoizeSessionAreas(func(id string) projectroot.SessionAreas {
			areas, _ := m.scratch.SessionAreasFor(ctx, id)
			return areas
		})
		info.SessionAreas = areasFor(sess.ID)
		info.AreasForSession = areasFor
	}
	if boundary := api.UserIntentBoundary(originals); boundary > 0 {
		request := originals[boundary-1] //nolint:gosec // UserIntentBoundary returns an index within originals.
		info.CurrentRequest = &request
		info.LatestUserRequestID = request.ID
	}
	return info
}

// model uses the same routed selection as the receiving coordinator.
func (m *Service) Model(ctx context.Context, sess *api.Session) (string, string) {
	if m == nil || sess == nil {
		return "", ""
	}
	if m.router != nil {
		var roots []string
		if m.Workspace != nil {
			roots = m.Workspace.SettingsRoots(ctx, sess)
		}
		selection, err := m.router.WithOverlayRoots(roots).ResolveSession(ctx, sess)
		if err == nil && selection != nil {
			return selection.ProviderID, selection.Model
		}
	}
	return sess.ProviderID, sess.Model
}

// SessionContext returns debug context stats for a session, measured against the
// compacted view the model actually sees.
func (m *Service) SessionContext(ctx context.Context, sessionID string) (api.SessionContextResponse, error) {
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return api.SessionContextResponse{}, err
	}
	history, err := m.Load(ctx, sess)
	if err != nil {
		return api.SessionContextResponse{}, err
	}
	_, report := m.Assemble(ctx, sess, history, "")
	est := m.BudgetTokens(ctx, sess, report.TokensAfter)
	cfg := m.compactionConfig(ctx, sess)
	remaining := 0
	if m.Compactor != nil {
		remaining = compaction.BudgetRemaining(cfg.TargetTokens, est)
	}
	return api.SessionContextResponse{
		EstimatedTokens:      est,
		BudgetRemaining:      remaining,
		CompactionGeneration: sess.CompactionGeneration,
		OversizedChunks:      len(compaction.FindOversizedChunks(compaction.ContextMessagesFromAPI(history), cfg, nil)),
	}, nil
}

func (m *Service) compactionConfig(ctx context.Context, sess *api.Session) compaction.CompactionConfig {
	if m == nil {
		return compaction.DefaultCompactionConfig()
	}
	if m.Limits == nil || sess == nil {
		cfg := compaction.DefaultCompactionConfig()
		if m.Compactor != nil {
			cfg = m.Compactor.Config()
		}
		if sess != nil && sess.IsWorkerChild() {
			cfg = compaction.WorkerChildCompactionConfig(cfg)
		}
		return cfg
	}
	resolved := *sess
	resolved.ProviderID, resolved.Model = m.Model(ctx, sess)
	cfg := m.Limits.Compaction(ctx, &resolved)
	if sess.IsWorkerChild() {
		cfg = compaction.WorkerChildCompactionConfig(cfg)
	}
	return cfg
}
