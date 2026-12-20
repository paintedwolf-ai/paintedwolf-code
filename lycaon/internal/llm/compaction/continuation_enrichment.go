package compaction

import (
	"context"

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
	summary, sources, gap, err := c.summarizePrefix(ctx, info, prefix, beforeCall)
	return applySynthesisResult(record, summary, sources, gap, c.cfg.MaxContinuationSources, err)
}

func applySynthesisResult(record *messageview.Continuation, summary compactionSummary, sources []messageview.ContinuationSource, gap prefixGapState, maxSources int, err error) (*messageview.Continuation, error) {
	enriched := messageview.CloneContinuation(record)
	dispositions := make(map[string]string)
	for _, source := range sources {
		if !source.NeedsSynthesis() {
			dispositions[source.MessageID] = source.Disposition
		}
	}
	if len(dispositions) == 0 && err != nil {
		return nil, err
	}
	existingSummarized := make(map[string]bool, len(enriched.Sources))
	for i, source := range enriched.Sources {
		if disposition, ok := dispositions[source.MessageID]; ok {
			enriched.Sources[i].Disposition = disposition
		}
		if !enriched.Sources[i].NeedsSynthesis() {
			existingSummarized[source.MessageID] = true
		}
	}
	mergedInput := make([]messageview.ContinuationSource, 0, len(sources))
	for _, source := range sources {
		if source.NeedsSynthesis() && existingSummarized[source.MessageID] {
			continue
		}
		mergedInput = append(mergedInput, source)
	}
	allSources := mergeAllContinuationSources(enriched, mergedInput)
	enriched.Sources = capContinuationSources(allSources, maxSources)
	enriched.UnsummarizedGapOrd = minPositiveOrd(gap.unreadGapOrd, omittedUnsummarizedOrd(allSources, enriched.Sources))
	priorThrough := max(record.SummaryThroughOrd, gap.scannedThroughOrd)
	enriched.SummaryThroughOrd = summarizedThrough(priorThrough, gap.unreadGapOrd, allSources)
	enriched.Summary = summaryRecord(summary)
	enriched.Reason = messageview.ContinuationReasonSummarized
	if err != nil || enriched.SummaryThroughOrd < enriched.ThroughOrd || enriched.UnsummarizedGapOrd > 0 {
		enriched.Reason = messageview.ContinuationReasonReferencesOnly
	}
	return enriched, nil
}
