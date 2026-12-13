package history

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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

// omittedIntervalsInRange computes the exact contiguous omitted ordinal
// intervals strictly inside (covered, oldest) that are absent from retained.
func omittedIntervalsInRange(covered, oldest int64, retained []api.Message) []modelcall.HistoryOmissionInterval {
	if oldest <= covered+1 {
		return nil
	}
	kept := make(map[int64]bool, len(retained))
	for _, row := range retained {
		if row.Ord > covered && row.Ord < oldest {
			kept[row.Ord] = true
		}
	}
	var intervals []modelcall.HistoryOmissionInterval
	var start int64
	for ord := covered + 1; ord < oldest; ord++ {
		if kept[ord] {
			if start > 0 {
				intervals = append(intervals, modelcall.HistoryOmissionInterval{From: start, Through: ord - 1})
				start = 0
			}
			continue
		}
		if start == 0 {
			start = ord
		}
	}
	if start > 0 {
		intervals = append(intervals, modelcall.HistoryOmissionInterval{From: start, Through: oldest - 1})
	}
	return intervals
}

// tailOmissionNotice names rows between coverage and the canonical tail that hard
// limits left out, excluding any retained rows in that span.
func tailOmissionNotice(ctx context.Context, recallAvailable func(context.Context, *api.Session) bool, sess *api.Session, covered, oldest int64, tail []api.Message) (*api.Message, error) {
	intervals := omittedIntervalsInRange(covered, oldest, tail)
	if len(intervals) == 0 {
		return nil, nil
	}
	last := intervals[len(intervals)-1]
	return omissionNotice(ctx, recallAvailable, sess, historyCoverageNoticeID, last.From, last.Through)
}

// tailOmissionNotices renders one coverage notice per disjoint omitted ordinal
// interval strictly inside (covered, oldest), excluding every retained row.
func tailOmissionNotices(ctx context.Context, recallAvailable func(context.Context, *api.Session) bool, sess *api.Session, covered, oldest int64, retained []api.Message) ([]api.Message, error) {
	intervals := omittedIntervalsInRange(covered, oldest, retained)
	if len(intervals) == 0 {
		return nil, nil
	}
	out := make([]api.Message, 0, len(intervals))
	for _, iv := range intervals {
		notice, err := omissionNotice(ctx, recallAvailable, sess, historyCoverageNoticeID, iv.From, iv.Through)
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
