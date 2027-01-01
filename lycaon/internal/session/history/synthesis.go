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
	first, last        attemptSource
	through, from, gap int64
	rows               int
	pendingDigest      string
	provider, model    string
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
	source := synthesisSource{
		rows: len(originals),
		from: snapshot.Continuation.SummaryThroughOrd, through: snapshot.Continuation.ThroughOrd,
		gap:           snapshot.Continuation.UnsummarizedGapOrd,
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
	promoted := false
	var err error
	defer func() { logSynthesisOutcome(ctx, info.ID, snapshot.Generation, source, calls, promoted, err) }()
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
			var pubErr error
			promoted, pubErr = e.publishWithRevision(publishCtx, sc, info, snapshot, enriched, chunkRevision)
			return pubErr
		})
	})
}

func logSynthesisOutcome(ctx context.Context, id string, generation int, source synthesisSource, calls int, promoted bool, err error) {
	outcome, reason := "staged", ""
	if promoted {
		outcome = "published"
	}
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
	// The stored view follows writes that change nothing it reads, so it and not
	// the snapshot says whether the source still holds.
	view, ok, err := e.compactions.GetCompactionView(ctx, info.ID)
	if err != nil {
		return err
	}
	if !ok || view.Generation != snapshot.Generation {
		return synthesisStale
	}
	current, err := e.compactions.CompactionViewCurrent(ctx, info.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err == nil && !current {
		return synthesisStale
	}
	return err
}

func (e continuationEnrichment) publishWithRevision(ctx context.Context, sc *compaction.SimpleCompactor, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation, chunkRevision int64) (bool, error) {
	if err := e.checkSnapshot(ctx, info, snapshot); err != nil {
		return false, err
	}
	view, ok, err := e.compactions.GetCompactionView(ctx, info.ID)
	if err != nil {
		return false, err
	}
	if !ok || view.Continuation == nil {
		return false, synthesisNoContinuation
	}
	if view.Generation != snapshot.Generation {
		return false, synthesisStale
	}
	if view.Continuation.ThroughOrd != enriched.ThroughOrd || !continuationAdvanced(view.Continuation, enriched) {
		return false, synthesisNoAdvance
	}
	// The stored view has followed writes that changed nothing it reads.
	snapshot.SourceSeq = view.SourceSeq
	// A record without findings gives a request nothing that is worth keeping its
	// prefix for.
	immediate := !view.Continuation.HasSummary() || !e.cutoffs.hasSession(info.ID)
	if err := fitSynthesisProjection(ctx, sc, view, enriched); err != nil {
		return false, err
	}
	return e.pending.stage(ctx, e.compactions, immediate, info, snapshot, view, chunkRevision)
}

// fitSynthesisProjection turns view into its replacement with the enriched
// record, within the room that the cut reserved for it.
func fitSynthesisProjection(ctx context.Context, sc *compaction.SimpleCompactor, view *store.CompactionView, enriched *messageview.Continuation) error {
	if compactionSummaryIndex(view.Messages) < 0 {
		return synthesisNoSummaryPart
	}
	if err := putRecord(ctx, sc, view, enriched); err != nil {
		return err
	}
	if enriched.Level == messageview.ContinuationLevelReferences {
		return synthesisWouldGrow
	}
	view.Generation++
	view.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(view.Messages))
	return nil
}

// putRecord gives view the record and its text. Every replacement of a
// published record passes here, so all keep to the room of the last cut. A
// record stored before cuts reserved room gets it from the sizes of its cut.
func putRecord(ctx context.Context, sc *compaction.SimpleCompactor, view *store.CompactionView, record *messageview.Continuation) error {
	view.Continuation = record
	index := compactionSummaryIndex(view.Messages)
	if index < 0 {
		return nil
	}
	view.Messages = append([]api.Message(nil), view.Messages...)
	row := &view.Messages[index]
	if record.RenderTokens == 0 {
		record.RenderTokens = sc.RecordRoom(row.Content, view.TokensBefore, view.TokensAfter)
	}
	text, err := compaction.RenderContinuation(ctx, record, 0)
	if err != nil {
		return err
	}
	row.Content = text
	row.ContentParts = append([]api.MessageContentPart(nil), row.ContentParts...)
	row.ContentParts[0].Content = text
	return nil
}

func pendingSourcesDigest(sources []messageview.ContinuationSource) string {
	var keys []string
	for _, src := range sources {
		if src.IsPendingReference() {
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
	if prior.UnsummarizedGapOrd > 0 && (enriched.UnsummarizedGapOrd == 0 || enriched.UnsummarizedGapOrd > prior.UnsummarizedGapOrd) {
		return true
	}
	priorPending := make(map[string]bool)
	for _, src := range prior.Sources {
		if src.IsPendingReference() {
			priorPending[src.MessageID] = true
		}
	}
	for _, src := range enriched.Sources {
		if priorPending[src.MessageID] && !src.IsPendingReference() {
			return true
		}
	}
	return false
}
