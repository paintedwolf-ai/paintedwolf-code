package history

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// omissionSignalPrefix starts the HostSignalID of a request's history omission
// notice. formatOmissionSignal and parseOmissionSignal are its only formatter
// and parser.
const omissionSignalPrefix = "history-omission:"

func effectiveRecallAvailable(ctx context.Context, recallAvailable func(context.Context, *api.Session) bool, sess *api.Session) bool {
	if req := toolreach.FromContext(ctx); req.Known() {
		return req.Status("recall") == toolreach.Callable
	}
	return recallAvailable != nil && recallAvailable(ctx, sess)
}

func formatOmissionSignal(from, through int64) string {
	if from <= 0 || through < from {
		return ""
	}
	return omissionSignalPrefix + strconv.FormatInt(from, 10) + ":" + strconv.FormatInt(through, 10)
}

func parseOmissionSignal(signalID string) (int64, int64, bool) {
	rest, ok := strings.CutPrefix(signalID, omissionSignalPrefix)
	if !ok {
		return 0, 0, false
	}
	fromStr, throughStr, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, 0, false
	}
	from, err1 := strconv.ParseInt(fromStr, 10, 64)
	through, err2 := strconv.ParseInt(throughStr, 10, 64)
	if err1 != nil || err2 != nil || from <= 0 || through < from {
		return 0, 0, false
	}
	return from, through, true
}

func recallReach(ctx context.Context, recallAvailable bool) toolreach.Request {
	if !recallAvailable {
		return toolreach.Offered(nil)
	}
	if req := toolreach.FromContext(ctx); req.Known() {
		return req
	}
	return toolreach.Offered(nil)
}

func isHistoryCoverageNoticeID(id string) bool {
	return messageview.IsHistoryCoverageNoticeID(id)
}

func historyCoverageNoticeIDForInterval(iv modelcall.HistoryOmissionInterval, isLast bool) string {
	if isLast {
		return historyCoverageNoticeID
	}
	return historyCoverageNoticeID + ":" + strconv.FormatInt(iv.From, 10) + ":" + strconv.FormatInt(iv.Through, 10)
}

// omittedIntervalsInRange computes exact contiguous omitted ordinal intervals
// strictly inside (covered, oldest) by walking only the sorted distinct
// retained ordinals in that span (O(k log k), never looping over missing rows).
func omittedIntervalsInRange(covered, oldest int64, retained []api.Message) []modelcall.HistoryOmissionInterval {
	if oldest <= covered+1 {
		return nil
	}
	var kept []int64
	for _, row := range retained {
		if row.Ord > covered && row.Ord < oldest {
			kept = append(kept, row.Ord)
		}
	}
	slices.Sort(kept)
	kept = slices.Compact(kept)
	var intervals []modelcall.HistoryOmissionInterval
	cur := covered + 1
	for _, ord := range kept {
		if ord > cur {
			intervals = append(intervals, modelcall.HistoryOmissionInterval{From: cur, Through: ord - 1})
		}
		cur = ord + 1
	}
	if cur < oldest {
		intervals = append(intervals, modelcall.HistoryOmissionInterval{From: cur, Through: oldest - 1})
	}
	return intervals
}

// tailOmissionNotices renders one coverage notice per disjoint omitted ordinal
// interval strictly inside (covered, oldest), excluding every retained row.
// When multiple disjoint gaps exist, earlier notices carry distinct bounded
// IDs so provenance SourceIDs never collide.
func tailOmissionNotices(ctx context.Context, recallAvailable func(context.Context, *api.Session) bool, sess *api.Session, covered, oldest int64, retained []api.Message) ([]api.Message, error) {
	return omissionNoticesForRecallInRange(ctx, recallAvailable != nil && recallAvailable(ctx, sess), covered, oldest, retained)
}

func omissionNoticesForRecallInRange(ctx context.Context, recall bool, covered, oldest int64, retained []api.Message) ([]api.Message, error) {
	intervals := omittedIntervalsInRange(covered, oldest, retained)
	if len(intervals) == 0 {
		return nil, nil
	}
	out := make([]api.Message, 0, len(intervals))
	for i, iv := range intervals {
		id := historyCoverageNoticeIDForInterval(iv, i == len(intervals)-1)
		notice, err := omissionNoticeForRecall(ctx, recall, id, iv.From, iv.Through)
		if err != nil {
			return nil, err
		}
		if notice != nil {
			out = append(out, *notice)
		}
	}
	return out, nil
}

// insertHistoryCoverageNotices places each omission notice immediately before
// the first retained row following its omitted interval so preserved openers
// and surviving older intents remain stably ordered around exact disjoint gaps.
func insertHistoryCoverageNotices(history []api.Message, notices []api.Message, fallbackTailOrd int64) []api.Message {
	if len(notices) == 0 {
		return history
	}
	out := slices.Clone(history)
	for _, notice := range notices {
		targetAfter := fallbackTailOrd
		if _, through, ok := parseOmissionSignal(notice.HostSignalID); ok {
			targetAfter = through + 1
		}
		at := 0
		for at < len(out) && (out[at].Ord <= 0 || out[at].Ord < targetAfter) {
			at++
		}
		out = slices.Insert(out, at, notice)
	}
	return out
}

// omissionNotice is reference-only: it establishes no summary coverage.
func omissionNotice(ctx context.Context, recallAvailable func(context.Context, *api.Session) bool, sess *api.Session, id string, from, through int64) (*api.Message, error) {
	return omissionNoticeForRecall(ctx, recallAvailable != nil && recallAvailable(ctx, sess), id, from, through)
}

func omissionNoticeForRecall(ctx context.Context, recall bool, id string, from, through int64) (*api.Message, error) {
	text, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, recall), guidance.CompactionContinuationRecordRef, map[string]any{
		"level": "references", "through_ord": through, "omitted_from_ord": from, "omitted_through_ord": through,
	})
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		HostSignalID: formatOmissionSignal(from, through), ContextPinned: true, Content: text,
	}, nil
}

func omissionFallbackNoticeForRecall(ctx context.Context, recall bool, id string, coveredThroughOrd int64) (*api.Message, error) {
	vars := map[string]any{"level": "references"}
	if coveredThroughOrd > 0 {
		vars["through_ord"] = coveredThroughOrd
	}
	text, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, recall), guidance.CompactionContinuationRecordRef, vars)
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		ContextPinned: true, Content: text,
	}, nil
}
