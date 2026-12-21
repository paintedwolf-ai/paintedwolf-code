package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type synthesisDiscard string

func (r synthesisDiscard) Error() string { return string(r) }

const (
	synthesisStale          synthesisDiscard = "stale"
	synthesisModelChanged   synthesisDiscard = "model_changed"
	synthesisNoContinuation synthesisDiscard = "no_continuation"
	synthesisNoAdvance      synthesisDiscard = "no_advance"
	synthesisNoSummaryPart  synthesisDiscard = "no_summary_part"
	synthesisWouldGrow      synthesisDiscard = "would_grow"
)

type synthesisSource struct {
	first, last     attemptSource
	through, from   int64
	rows            int
	pendingDigest   string
	provider, model string
}

// continuationEnrichment improves a published continuation in the background. It
// keeps the no-advance memo and publishes only while the snapshot it read is current.
type continuationEnrichment struct {
	sessions    Sessions
	compactions Compaction
	gate        *lifecycle.State
	runner      *Runner
	model       func(context.Context, *api.Session) (string, string)
	attempts    *scopedstore.LRU[synthesisSource]
	pending     *pendingEnrichment
	cutoffs     *cutoffTracker
}

func (m *Service) continuationEnricher() continuationEnrichment {
	return continuationEnrichment{sessions: m.sessionStore, compactions: m.compactionStore, gate: m.Gate,
		runner: m.Runner, model: m.Model, attempts: &m.synthesisAttempts, pending: &m.enrichment, cutoffs: &m.cutoffs}
}

// schedule starts optional enrichment for the published baseline.
func (e continuationEnrichment) schedule(ctx context.Context, sc *compaction.SimpleCompactor, info compaction.SessionInfo, originals []api.Message, snapshot store.CompactionView) {
	if snapshot.Continuation == nil || ctx.Err() != nil {
		return
	}
	token, err := e.gate.Capture(ctx, info.ID)
	if err != nil {
		return
	}
	_ = e.gate.WithSessionTreeAdmission(ctx, info.ID, func() error {
		if !e.gate.MayDrain(token) {
			return lifecycle.ErrStopping
		}
		e.runner.Synthesis.StartLatest(ctx, info.ID, func(workCtx context.Context) {
			e.run(workCtx, token, sc, info, originals, snapshot)
		})
		return nil
	})
}

func (e continuationEnrichment) run(ctx context.Context, token lifecycle.Turn, sc *compaction.SimpleCompactor, info compaction.SessionInfo, originals []api.Message, snapshot store.CompactionView) {
	// With no removed rows the pass only re-offers referenced sources, so its
	// identity is the coverage range alone.
	source := synthesisSource{
		rows: len(originals),
		from: snapshot.Continuation.SummaryThroughOrd, through: snapshot.Continuation.ThroughOrd,
		pendingDigest: pendingSourcesDigest(snapshot.Continuation.Sources),
		provider:      info.ProviderID, model: info.Model,
	}
	if len(originals) > 0 {
		source.first = attemptSource{ord: originals[0].Ord, id: originals[0].ID}
		source.last = attemptSource{ord: originals[len(originals)-1].Ord, id: originals[len(originals)-1].ID}
	}
	for _, row := range originals {
		source.last.seq = max(source.last.seq, row.Seq)
	}
	calls := 0
	var err error
	defer func() { logSynthesisOutcome(ctx, info.ID, snapshot.Generation, source, calls, err) }()
	chunkRevision, revErr := e.pending.nextRevision(ctx, e.compactions, info.ID)
	if revErr != nil {
		err = revErr
		return
	}
	beforeCall := func(callCtx context.Context) error {
		if err := e.checkSnapshot(callCtx, info, snapshot); err != nil {
			return err
		}
		if calls == 0 {
			if prior, ok := e.attempts.Load(info.ID); ok && prior == source {
				return synthesisNoAdvance
			}
			e.attempts.Store(info.ID, source)
		}
		calls++
		return nil
	}
	var enriched *messageview.Continuation
	enriched, err = sc.EnrichContinuation(ctx, info, originals, snapshot.Continuation, beforeCall)
	if err != nil {
		return
	}
	err = e.runner.Execute(ctx, info.ID, func(publishCtx context.Context) error {
		return e.gate.WithSessionTreeAdmission(publishCtx, info.ID, func() error {
			if !e.gate.MayDrain(token) {
				return synthesisStale
			}
			return e.publishWithRevision(publishCtx, info, snapshot, enriched, chunkRevision)
		})
	})
}

func logSynthesisOutcome(ctx context.Context, id string, generation int, source synthesisSource, calls int, err error) {
	outcome, reason := "published", ""
	var diagnostic error
	var discard synthesisDiscard
	switch {
	case errors.As(err, &discard):
		outcome, reason = "discarded", string(discard)
	case errors.Is(err, context.Canceled):
		outcome, reason = "discarded", string(synthesisStale)
	case err != nil:
		outcome, reason, diagnostic = "discarded", "error", err
	}
	slog.InfoContext(ctx, "continuation synthesis settled", "session_id", id,
		"outcome", outcome, "reason", reason, "error", diagnostic,
		"generation", generation, "summary_after_ord", source.from,
		"through_ord", source.through, "source_first_ord", source.first.ord, "source_last_ord", source.last.ord, "model_calls", calls)
}

func (e continuationEnrichment) checkSnapshot(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView) error {
	sess, err := e.sessions.Get(ctx, info.ID)
	if err != nil {
		return err
	}
	if sess.CompactionGeneration != snapshot.Generation {
		return synthesisStale
	}
	provider, model := e.model(ctx, sess)
	if provider != info.ProviderID || model != info.Model {
		return synthesisModelChanged
	}
	current, err := e.compactions.CompactionViewCurrent(ctx, info.ID, snapshot.CoveredThroughOrd, snapshot.CoveredThroughID, snapshot.SourceSeq)
	if err == nil && !current {
		return synthesisStale
	}
	return err
}

func (m *Service) publishSynthesisWithRevision(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation, chunkRevision int64) error {
	return m.continuationEnricher().publishWithRevision(ctx, info, snapshot, enriched, chunkRevision)
}

func (e continuationEnrichment) publishWithRevision(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation, chunkRevision int64) error {
	if err := e.checkSnapshot(ctx, info, snapshot); err != nil {
		return err
	}
	view, ok, err := e.compactions.GetCompactionView(ctx, info.ID)
	if err != nil {
		return err
	}
	if !ok || view.Continuation == nil {
		return synthesisNoContinuation
	}
	if view.Generation != snapshot.Generation {
		return synthesisStale
	}
	if view.Continuation.ThroughOrd != enriched.ThroughOrd || !continuationAdvanced(view.Continuation, enriched) {
		return synthesisNoAdvance
	}
	if err := fitSynthesisProjection(ctx, info, view, enriched); err != nil {
		return err
	}
	return e.pending.stage(ctx, e.compactions, !e.cutoffs.hasSession(info.ID), info, snapshot, view, chunkRevision)
}

// fitSynthesisProjection builds the replacement on a detached view.
func fitSynthesisProjection(ctx context.Context, info compaction.SessionInfo, view *store.CompactionView, enriched *messageview.Continuation) error {
	index := -1
	for i, row := range view.Messages {
		if messageview.IsCompactionSummary(row.ContentParts) {
			index = i
			break
		}
	}
	if index < 0 {
		return synthesisNoSummaryPart
	}
	messages := append([]api.Message(nil), view.Messages...)
	row := messages[index]
	budget := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI([]api.Message{row}))
	enriched.RenderTokens = max(1, budget)
	text, err := compaction.RenderContinuation(ctx, enriched, info.RecallAvailable, 0)
	if err != nil {
		return err
	}
	row.Content = text
	row.ContentParts = append([]api.MessageContentPart(nil), row.ContentParts...)
	row.ContentParts[0].Content = text
	messages[index] = row
	fits, err := compaction.ProjectionDoesNotGrow(info, view.Messages, messages)
	if err != nil {
		return err
	}
	if !fits || enriched.Level == messageview.ContinuationLevelReferences {
		return synthesisWouldGrow
	}
	view.Messages = messages
	view.Continuation = enriched
	view.Generation++
	view.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(messages))
	return nil
}

func isPendingReferenceSource(src messageview.ContinuationSource) bool {
	return src.Disposition == messageview.ContinuationSourceReference && !src.SummaryEvicted
}

func pendingSourcesDigest(sources []messageview.ContinuationSource) string {
	var keys []string
	for _, src := range sources {
		if isPendingReferenceSource(src) {
			keys = append(keys, fmt.Sprintf("%d:%s", src.Ord, src.MessageID))
		}
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func continuationAdvanced(prior, enriched *messageview.Continuation) bool {
	if prior == nil || enriched == nil {
		return false
	}
	if enriched.SummaryThroughOrd > prior.SummaryThroughOrd {
		return true
	}
	if enriched.SummaryThroughOrd < prior.SummaryThroughOrd {
		return false
	}
	priorPending := make(map[string]bool)
	for _, src := range prior.Sources {
		if isPendingReferenceSource(src) {
			priorPending[src.MessageID] = true
		}
	}
	for _, src := range enriched.Sources {
		if priorPending[src.MessageID] && !isPendingReferenceSource(src) {
			return true
		}
	}
	return false
}
