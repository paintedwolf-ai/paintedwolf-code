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
	summary, sources, err := c.summarizePrefix(modelcall.WithSessionProducerKind(ctx, modelcall.ProducerCompactionEnrichment), info, prefix, beforeCall)
	return applySynthesisResult(record, summary, sources, err)
}

func applySynthesisResult(record *messageview.Continuation, summary compactionSummary, sources []messageview.ContinuationSource, err error) (*messageview.Continuation, error) {
	enriched := messageview.CloneContinuation(record)
	byID := make(map[string]messageview.ContinuationSource, len(sources))
	hasSummarized := false
	for _, source := range sources {
		byID[source.MessageID] = source
		if source.Disposition != messageview.ContinuationSourceReference {
			hasSummarized = true
		}
	}
	if !hasSummarized && err != nil {
		return nil, err
	}
	if len(enriched.Sources) == 0 && len(sources) > 0 {
		enriched.Sources = append([]messageview.ContinuationSource(nil), sources...)
	} else {
		for i, source := range enriched.Sources {
			if updated, ok := byID[source.MessageID]; ok {
				enriched.Sources[i].Disposition = updated.Disposition
				enriched.Sources[i].SummaryPages = append([]uint64(nil), updated.SummaryPages...)
				enriched.Sources[i].SummaryComplete = updated.SummaryComplete
				enriched.Sources[i].SummaryEvicted = updated.SummaryEvicted
			}
		}
	}
	reconcileSourceDispositions(enriched.Sources, summary)
	enriched.SummaryThroughOrd = summarizedThrough(enriched.Sources)
	enriched.NextSummaryPageID = summary.NextSummaryPageID
	enriched.Summary = summaryRecord(summary)
	enriched.Reason = messageview.ContinuationReasonSummarized
	if err != nil || enriched.SummaryThroughOrd < enriched.ThroughOrd || hasPendingReferenceSource(enriched.Sources) {
		enriched.Reason = messageview.ContinuationReasonReferencesOnly
	}
	return enriched, nil
}
