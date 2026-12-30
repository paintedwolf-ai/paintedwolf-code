package history

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// prepareRequestHistory restores the active instruction before reserving its tokens.
func prepareRequestHistory(ctx context.Context, service *Service, sess *api.Session, history []api.Message, req modelcall.CompletionRequest) ([]api.Message, modelcall.CompletionRequest, error) {
	recall := toolreach.FromContext(ctx).Status("recall") == toolreach.Callable
	var omission requestOmission
	if service != nil && (service.sessionStore != nil && service.transcriptStore != nil && service.compactionStore != nil) && sess != nil {
		readCtx, readSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryRead, observability.PhaseOwner{}, nil)
		var err error
		history, err = withCurrentRequest(readCtx, service.sessionStore, service.transcriptStore, sess, history)
		readSpan.End(err)
		if err != nil {
			return nil, req, err
		}
	}
	projection := projectRequest(req.Messages, history)
	rows := messageview.PreserveRequestIntent(projection.history, history)
	// Only a frame without coordinates needs the stored prefix. Read its
	// watermark and the surviving ordinals from the same revision.
	if service != nil && service.compactionStore != nil && sess != nil && slices.ContainsFunc(rows, func(row api.Message) bool {
		_, _, bounded := coverageNoticeInterval(row)
		return isRequestCoverage(row) && !bounded
	}) {
		snap, err := service.compactionStore.ReadHistorySnapshot(ctx, sess.ID, 1)
		if err != nil {
			return nil, req, err
		}
		if snap.ViewCurrent {
			omission.view = snap.View
		}
		omission.source = historySpans(snap.Canonical, snap.Earlier)
	}
	rows, err := restoreRequestOmissions(ctx, omission, history, rows, recall)
	if err != nil {
		return nil, req, err
	}
	req.Messages = projection.replace(rows)
	return history, req, nil
}

func validateRequestIntent(source, messages []api.Message) error {
	intent, ok := api.LastUserIntentMessage(source)
	if !ok {
		return nil
	}
	for _, row := range messages {
		if row.ID == intent.ID && api.IsUserIntentMessage(row) {
			return nil
		}
	}
	return fmt.Errorf("fitted request lost active instruction %q", intent.ID)
}

func isRequestCoverage(row api.Message) bool {
	return row.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(row)
}

func restoreRequestOmissions(ctx context.Context, omission requestOmission, source, rows []api.Message, recall bool) ([]api.Message, error) {
	var cuts []modelcall.HistoryOmissionInterval
	var carrier, fallback *api.Message
	var kept []api.Message
	if slices.ContainsFunc(rows, isRequestCoverage) {
		for i, row := range rows {
			if !isRequestCoverage(row) {
				kept = append(kept, row)
				continue
			}
			if carrier == nil && len(row.ContentParts) > 0 && row.ContentParts[0].Source == api.ContentSourceAuthorityNotice {
				carrier = &rows[i]
			}
			from, through, ok := resolveExistingOmissionBounds(omission.view, source, rows, i)
			if !ok {
				fallback = &rows[i]
				continue
			}
			cuts = append(cuts, omittedIntervalsInRange(from-1, through+1, rows)...)
		}
	} else {
		if slices.ContainsFunc(rows, isCompactionSummaryOrCheckpoint) {
			return rows, nil
		}
		kept = rows
		cuts = disjointOmissionIntervals(source, rows)
		for _, row := range source {
			if from, through, ok := coverageNoticeInterval(row); ok {
				cuts = append(cuts, omittedIntervalsInRange(from-1, through+1, rows)...)
			}
		}
	}
	if len(cuts) == 0 && fallback == nil {
		return kept, nil
	}
	if omission.source == nil {
		omission.source = historySpans(source, nil)
	}
	intervals := omittedFromSource(omission.source, modelcall.MergeOmissionIntervals(cuts))
	notices, err := renderOmissionNoticesForIntervals(ctx, recall, intervals, fallback != nil)
	if err != nil {
		return nil, err
	}
	if fallback != nil {
		var covered int64
		if omission.view != nil {
			covered = omission.view.CoveredThroughOrd
		}
		notice, err := omissionFallbackNoticeForRecall(ctx, recall, fallback.ID, covered)
		if err != nil {
			return nil, err
		}
		notices = append(notices, *notice)
	}
	if carrier != nil && len(notices) > 0 {
		notices[0] = preserveAuthorityNoticePrefix(*carrier, notices[0])
	}
	return insertHistoryCoverageNotices(kept, notices, 0), nil
}

func resolveExistingOmissionBounds(view *store.CompactionView, source, rows []api.Message, noticeIdx int) (int64, int64, bool) {
	row := rows[noticeIdx]
	if from, through, ok := coverageNoticeInterval(row); ok {
		return from, through, true
	}
	for _, src := range source {
		if isRequestCoverage(src) && (src.ID == row.ID || row.ID == "") {
			if from, through, ok := coverageNoticeInterval(src); ok {
				return from, through, true
			}
		}
	}
	withoutNotice := slices.Delete(slices.Clone(rows), noticeIdx, noticeIdx+1)
	var covered int64
	if view != nil {
		covered = view.CoveredThroughOrd
	}
	firstDropped, throughDropped := omittedOrdinals(source, compaction.ContextMessagesFromAPI(withoutNotice))
	for _, after := range rows[noticeIdx+1:] {
		if after.Ord > covered && !after.ContextPinned {
			throughDropped = max(throughDropped, after.Ord-1)
			break
		}
	}
	_, from, through := (requestOmission{view: view}).interval(withoutNotice, firstDropped, throughDropped)
	for _, before := range rows[:noticeIdx] {
		if before.Ord > 0 && before.Ord >= from && before.Ord <= through {
			from = before.Ord + 1
		}
		if messageview.IsHistoryCoverageNotice(before) {
			if _, prevThrough, ok := coverageNoticeInterval(before); ok && prevThrough >= from && prevThrough <= through {
				from = prevThrough + 1
			}
		}
	}
	return from, through, from > 0 && through >= from
}

func preserveAuthorityNoticePrefix(existing, replacement api.Message) api.Message {
	if len(existing.ContentParts) == 0 || existing.ContentParts[0].Source != api.ContentSourceAuthorityNotice {
		return replacement
	}
	authPart := existing.ContentParts[0]
	replacement.ContentParts = []api.MessageContentPart{
		authPart,
		{
			Content:   replacement.Content,
			Origin:    replacement.Origin,
			Authority: replacement.Authority,
			TrustTier: replacement.TrustTier,
		},
	}
	replacement.Content = authPart.Content + "\n\n" + replacement.Content
	replacement.RequestAssembly.ModelProjected = existing.RequestAssembly.ModelProjected
	return replacement
}
