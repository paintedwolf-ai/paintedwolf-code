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
	var view *store.CompactionView
	if service != nil && (service.sessionStore != nil && service.transcriptStore != nil && service.compactionStore != nil) && sess != nil {
		readCtx, readSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryRead, observability.PhaseOwner{}, nil)
		var err error
		history, err = withCurrentRequest(readCtx, service.sessionStore, service.transcriptStore, sess, history)
		readSpan.End(err)
		if err != nil {
			return nil, req, err
		}
		view = service.requestView(ctx, sess)
	}
	projection := projectRequest(req.Messages, history)
	rows := messageview.PreserveRequestIntent(projection.history, history)
	rows, err := restoreRequestOmissions(ctx, view, history, rows, recall)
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

func restoreRequestOmissions(ctx context.Context, view *store.CompactionView, source, rows []api.Message, recall bool) ([]api.Message, error) {
	isCoverage := func(r api.Message) bool {
		return r.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(r)
	}
	if slices.ContainsFunc(rows, isCoverage) {
		updated := make([]api.Message, 0, len(rows))
		for i, existing := range rows {
			if !isCoverage(existing) {
				updated = append(updated, existing)
				continue
			}
			from, through, ok, shrankEmpty := resolveExistingOmissionBounds(view, source, rows, i)
			if shrankEmpty {
				continue
			}
			var (
				notice *api.Message
				err    error
			)
			if ok {
				notice, err = omissionNoticeForRecall(ctx, recall, existing.ID, from, through)
			} else {
				var covered int64
				if view != nil {
					covered = view.CoveredThroughOrd
				}
				notice, err = omissionFallbackNoticeForRecall(ctx, recall, existing.ID, covered)
			}
			if err != nil {
				return nil, err
			}
			updated = append(updated, preserveAuthorityNoticePrefix(existing, *notice))
		}
		return updated, nil
	}
	if slices.ContainsFunc(rows, isCompactionSummaryOrCheckpoint) {
		return rows, nil
	}
	from, through := omittedOrdinals(source, compaction.ContextMessagesFromAPI(rows))
	if through == 0 {
		return rows, nil
	}
	intervals := omittedFromSource(historySpans(source, nil), omittedIntervalsInRange(from-1, through+1, rows))
	if len(intervals) == 0 {
		return rows, nil
	}
	notices, err := renderOmissionNoticesForIntervals(ctx, recall, intervals, false)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(rows)
	for i := len(notices) - 1; i >= 0; i-- {
		iv := intervals[i]
		at := 0
		for at < len(out) && (out[at].Ord <= 0 || out[at].ContextPinned) {
			at++
		}
		for at < len(out) && out[at].Ord > 0 && out[at].Ord <= iv.Through {
			at++
		}
		out = slices.Insert(out, at, notices[i])
	}
	return out, nil
}

func trimRetainedOmissionBounds(from, through int64, rows []api.Message) (int64, int64, bool) {
	for from <= through && slices.ContainsFunc(rows, func(r api.Message) bool { return r.Ord == from }) {
		from++
	}
	for through >= from && slices.ContainsFunc(rows, func(r api.Message) bool { return r.Ord == through }) {
		through--
	}
	if from <= 0 || through < from {
		return 0, 0, false
	}
	return from, through, true
}

func resolveExistingOmissionBounds(view *store.CompactionView, source, rows []api.Message, noticeIdx int) (int64, int64, bool, bool) {
	withoutNotice := slices.Delete(slices.Clone(rows), noticeIdx, noticeIdx+1)
	row := rows[noticeIdx]
	if from, through, ok := coverageNoticeInterval(row); ok {
		trimmedFrom, trimmedThrough, valid := trimRetainedOmissionBounds(from, through, withoutNotice)
		return trimmedFrom, trimmedThrough, valid, !valid
	}
	for _, src := range source {
		if (src.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(src)) && (src.ID == row.ID || row.ID == "") {
			if from, through, ok := coverageNoticeInterval(src); ok {
				trimmedFrom, trimmedThrough, valid := trimRetainedOmissionBounds(from, through, withoutNotice)
				return trimmedFrom, trimmedThrough, valid, !valid
			}
		}
	}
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
	trimmedFrom, trimmedThrough, valid := trimRetainedOmissionBounds(from, through, withoutNotice)
	return trimmedFrom, trimmedThrough, valid, false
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
