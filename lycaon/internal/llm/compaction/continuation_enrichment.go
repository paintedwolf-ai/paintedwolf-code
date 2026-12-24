package compaction

import (
	"context"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// Baseline uses deterministic projections without making provider calls.
func (c *SimpleCompactor) Baseline() *SimpleCompactor {
	return NewSimpleCompactor(c.cfg, nil).WithContinuationRanker(c.ranker)
}

// EnrichContinuation synthesizes a captured source page without publishing it.
func (c *SimpleCompactor) EnrichContinuation(ctx context.Context, info SessionInfo, rows []api.Message, record *messageview.Continuation, beforeCall func(context.Context) error) (*messageview.Continuation, error) {
	info.PriorContinuation = record
	prefix := ContextMessagesFromAPI(api.DropDerivedMidTurnNotes(rows))
	summary, sources, gap, err := c.summarizePrefix(modelcall.WithSessionProducerKind(ctx, modelcall.ProducerCompactionEnrichment), info, prefix, beforeCall)
	return applySynthesisResult(record, summary, sources, gap, c.cfg.MaxContinuationSources, err)
}

func applySynthesisResult(record *messageview.Continuation, summary compactionSummary, sources []messageview.ContinuationSource, gap prefixGapState, maxSources int, err error) (*messageview.Continuation, error) {
	enriched := messageview.CloneContinuation(record)
	updates := make(map[string]messageview.ContinuationSource, len(sources))
	advanced := false
	for _, source := range sources {
		updates[source.MessageID] = source
		if !source.IsPendingReference() {
			advanced = true
		}
	}
	if !advanced && err != nil {
		return nil, err
	}
	for i, source := range enriched.Sources {
		updated, ok := updates[source.MessageID]
		if !ok {
			continue
		}
		delete(updates, source.MessageID)
		if updated.IsPendingReference() {
			continue
		}
		enriched.Sources[i].Disposition = updated.Disposition
		enriched.Sources[i].SummaryPages = append([]uint64(nil), updated.SummaryPages...)
		enriched.Sources[i].SummaryComplete = updated.SummaryComplete
		enriched.Sources[i].SummaryEvicted = updated.SummaryEvicted
	}
	recovered := make([]messageview.ContinuationSource, 0, len(updates))
	for _, source := range updates {
		recovered = append(recovered, source)
	}
	applyCoverage(enriched, mergeAllContinuationSources(enriched, recovered), summary, gap, maxSources, err)
	return enriched, nil
}

// Compute coverage before dropping recovery hints. Omitted references remain gaps.
func applyCoverage(record *messageview.Continuation, sources []messageview.ContinuationSource, summary compactionSummary, gap prefixGapState, maxSources int, err error) {
	reconcileSourceDispositions(sources, summary)
	record.SummaryThroughOrd = summarizedThrough(max(record.SummaryThroughOrd, gap.scannedThroughOrd), gap.unreadGapOrd, sources)
	record.Sources = capContinuationSources(sources, maxSources, record.SummaryThroughOrd)
	record.UnsummarizedGapOrd = minPositiveOrd(gap.unreadGapOrd, omittedUnsummarizedOrd(sources, record.Sources))
	record.NextSummaryPageID = summary.NextSummaryPageID
	record.Summary = summaryRecord(summary)
	record.Reason = messageview.ContinuationReasonSummarized
	if err != nil || record.SummaryThroughOrd < record.ThroughOrd || record.UnsummarizedGapOrd > 0 {
		record.Reason = messageview.ContinuationReasonReferencesOnly
	}
}
