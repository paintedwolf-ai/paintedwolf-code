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
func prepareRequestHistory(ctx context.Context, service *Service, records *requestRecords, sess *api.Session, history []api.Message, req modelcall.CompletionRequest) (*requestSource, modelcall.CompletionRequest, error) {
	recall := toolreach.FromContext(ctx).Status("recall") == toolreach.Callable
	source := &requestSource{rows: history}
	if service.ready() && sess != nil {
		readCtx, readSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryRead, observability.PhaseOwner{}, nil)
		var err error
		source.rows, err = withCurrentRequest(readCtx, service.sessionStore, service.transcriptStore, sess, history)
		readSpan.End(err)
		if err != nil {
			return nil, req, err
		}
		if req, err = service.readView(ctx, records, sess, source, req); err != nil {
			return nil, req, err
		}
		history = source.rows
	}
	projection := projectRequest(req.Messages, history)
	rows := messageview.PreserveRequestIntent(projection.history, history)
	rows, err := restoreRequestOmissions(ctx, source.view, history, rows, recall)
	if err != nil {
		return nil, req, err
	}
	req.Messages = projection.replace(rows)
	return source, req, nil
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
	notice, err := omissionNoticeForRecall(ctx, recall, historyCoverageNoticeID, from, through)
	if err != nil {
		return nil, err
	}
	at := 0
	for at < len(rows) && (rows[at].Ord <= 0 || rows[at].ContextPinned) {
		at++
	}
	return slices.Insert(slices.Clone(rows), at, *notice), nil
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
	if from, through, ok := parseOmissionSignal(row.HostSignalID); ok {
		trimmedFrom, trimmedThrough, valid := trimRetainedOmissionBounds(from, through, withoutNotice)
		return trimmedFrom, trimmedThrough, valid, !valid
	}
	for _, src := range source {
		if (src.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(src)) && (src.ID == row.ID || row.ID == "") {
			if from, through, ok := parseOmissionSignal(src.HostSignalID); ok {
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
			if _, prevThrough, ok := parseCoverageNoticeInterval(before); ok && prevThrough >= from && prevThrough <= through {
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
