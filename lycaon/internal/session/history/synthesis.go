package history

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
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
	provider, model string
}

// scheduleSynthesis starts optional enrichment for the published baseline.
func (m *Service) scheduleSynthesis(ctx context.Context, sc *compaction.SimpleCompactor, info compaction.SessionInfo, originals []api.Message, snapshot store.CompactionView) {
	if snapshot.Continuation == nil || len(originals) == 0 || ctx.Err() != nil {
		return
	}
	token, err := m.Gate.Capture(ctx, info.ID)
	if err != nil {
		return
	}
	_ = m.Gate.WithSessionTreeAdmission(ctx, info.ID, func() error {
		if !m.Gate.MayDrain(token) {
			return lifecycle.ErrStopping
		}
		m.Runner.Synthesis.StartLatest(ctx, info.ID, func(workCtx context.Context) {
			m.runSynthesis(workCtx, token, sc, info, originals, snapshot)
		})
		return nil
	})
}

func (m *Service) runSynthesis(ctx context.Context, token lifecycle.Turn, sc *compaction.SimpleCompactor, info compaction.SessionInfo, originals []api.Message, snapshot store.CompactionView) {
	source := synthesisSource{
		first: attemptSource{ord: originals[0].Ord, id: originals[0].ID},
		last:  attemptSource{ord: originals[len(originals)-1].Ord, id: originals[len(originals)-1].ID},
		rows:  len(originals),
		from:  snapshot.Continuation.SummaryThroughOrd, through: snapshot.Continuation.ThroughOrd,
		provider: info.ProviderID, model: info.Model,
	}
	for _, row := range originals {
		source.last.seq = max(source.last.seq, row.Seq)
	}
	calls := 0
	var err error
	defer func() { logSynthesisOutcome(ctx, info.ID, snapshot.Generation, source, calls, err) }()
	chunkRevision, revErr := nextEnrichmentRevision(ctx, m, info.ID)
	if revErr != nil {
		err = revErr
		return
	}
	beforeCall := func(callCtx context.Context) error {
		if err := checkSynthesisSnapshot(callCtx, m.sessionStore, m.compactionStore, m.Model, info, snapshot); err != nil {
			return err
		}
		if calls == 0 {
			if prior, ok := m.synthesisAttempts.Load(info.ID); ok && prior == source {
				return synthesisNoAdvance
			}
			m.synthesisAttempts.Store(info.ID, source)
		}
		calls++
		return nil
	}
	var enriched *messageview.Continuation
	enriched, err = sc.EnrichContinuation(ctx, info, originals, snapshot.Continuation, beforeCall)
	if err != nil {
		return
	}
	err = m.Runner.Execute(ctx, info.ID, func(publishCtx context.Context) error {
		return m.Gate.WithSessionTreeAdmission(publishCtx, info.ID, func() error {
			if !m.Gate.MayDrain(token) {
				return synthesisStale
			}
			return m.publishSynthesisWithRevision(publishCtx, info, snapshot, enriched, chunkRevision)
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

func checkSynthesisSnapshot(ctx context.Context, sessions Sessions, compactions Compaction, receiver func(context.Context, *api.Session) (string, string), info compaction.SessionInfo, snapshot store.CompactionView) error {
	sess, err := sessions.Get(ctx, info.ID)
	if err != nil {
		return err
	}
	if sess.CompactionGeneration != snapshot.Generation {
		return synthesisStale
	}
	provider, model := receiver(ctx, sess)
	if provider != info.ProviderID || model != info.Model {
		return synthesisModelChanged
	}
	current, err := compactions.CompactionViewCurrent(ctx, info.ID, snapshot.CoveredThroughOrd, snapshot.CoveredThroughID, snapshot.SourceSeq)
	if err == nil && !current {
		return synthesisStale
	}
	return err
}

func (m *Service) publishSynthesis(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation) error {
	chunkRevision, err := nextEnrichmentRevision(ctx, m, info.ID)
	if err != nil {
		return err
	}
	return m.publishSynthesisWithRevision(ctx, info, snapshot, enriched, chunkRevision)
}

func (m *Service) publishSynthesisWithRevision(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation, chunkRevision int64) error {
	if err := checkSynthesisSnapshot(ctx, m.sessionStore, m.compactionStore, m.Model, info, snapshot); err != nil {
		return err
	}
	view, ok, err := m.compactionStore.GetCompactionView(ctx, info.ID)
	if err != nil {
		return err
	}
	if !ok || view.Continuation == nil {
		return synthesisNoContinuation
	}
	if view.Generation != snapshot.Generation {
		return synthesisStale
	}
	if view.Continuation.ThroughOrd != enriched.ThroughOrd || view.Continuation.SummaryThroughOrd >= enriched.SummaryThroughOrd {
		return synthesisNoAdvance
	}
	if err := fitSynthesisProjection(ctx, info, view, enriched); err != nil {
		return err
	}
	return stageAndMaybeAdoptEnrichment(ctx, m, info, snapshot, view, chunkRevision)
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
	if !fits || enriched.Level == "references" {
		return synthesisWouldGrow
	}
	view.Messages = messages
	view.Continuation = enriched
	view.Generation++
	view.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(messages))
	return nil
}
