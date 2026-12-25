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
	"github.com/lycaon/lycaon/pkg/requestframe"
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
	return renderOmissionNoticesForIntervals(ctx, recall, omittedIntervalsInRange(covered, oldest, retained), false)
}

func renderOmissionNoticesForIntervals(ctx context.Context, recall bool, intervals []modelcall.HistoryOmissionInterval, reserveBareID bool) ([]api.Message, error) {
	if len(intervals) == 0 {
		return nil, nil
	}
	out := make([]api.Message, 0, len(intervals))
	for i, iv := range intervals {
		id := historyCoverageNoticeIDForInterval(iv, !reserveBareID && i == len(intervals)-1)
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

// parseCoverageNoticeInterval returns the inclusive [from, through] ordinal
// interval for a history coverage notice, preferring the structured interval on
// RequestAssembly and falling back to the host-written HostSignalID or bounded
// ID when transient assembly state is absent.
func parseCoverageNoticeInterval(msg api.Message) (int64, int64, bool) {
	if msg.RequestAssembly.OmittedFromOrd > 0 && msg.RequestAssembly.OmittedThroughOrd >= msg.RequestAssembly.OmittedFromOrd {
		return msg.RequestAssembly.OmittedFromOrd, msg.RequestAssembly.OmittedThroughOrd, true
	}
	if from, through, ok := parseOmissionSignal(msg.HostSignalID); ok {
		return from, through, true
	}
	rest, ok := strings.CutPrefix(msg.ID, historyCoverageNoticeID+":")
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

func mergeOmissionIntervals(raw []modelcall.HistoryOmissionInterval) []modelcall.HistoryOmissionInterval {
	if len(raw) <= 1 {
		return raw
	}
	slices.SortFunc(raw, func(a, b modelcall.HistoryOmissionInterval) int {
		if a.From != b.From {
			if a.From < b.From {
				return -1
			}
			return 1
		}
		if a.Through < b.Through {
			return -1
		}
		if a.Through > b.Through {
			return 1
		}
		return 0
	})
	merged := raw[:1]
	for _, iv := range raw[1:] {
		last := &merged[len(merged)-1]
		if iv.From <= last.Through+1 {
			if iv.Through > last.Through {
				last.Through = iv.Through
			}
			continue
		}
		merged = append(merged, iv)
	}
	return merged
}

// postViewOmissionNotices recomputes truthful post-adoption omission notices
// from pre-adoption notices after view adoption: parseable notices are clipped
// strictly above covered, split around retained rows in combined, and
// re-rendered (preserving any ContentSourceAuthorityNotice prefix once on the
// first rendered notice); unparseable notices are kept verbatim so request
// fitting can recover coordinates or fall back safely.
func postViewOmissionNotices(ctx context.Context, recall bool, notices []api.Message, covered int64, combined []api.Message) ([]api.Message, error) {
	var (
		raw              []modelcall.HistoryOmissionInterval
		unparseable      []api.Message
		authorityCarrier api.Message
		hasAuthority     bool
	)
	for _, n := range notices {
		from, through, ok := parseCoverageNoticeInterval(n)
		if !ok {
			unparseable = append(unparseable, n)
			continue
		}
		if !hasAuthority && len(n.ContentParts) > 0 && n.ContentParts[0].Source == api.ContentSourceAuthorityNotice {
			authorityCarrier = n
			hasAuthority = true
		}
		if from <= covered {
			from = covered + 1
		}
		if from > through {
			continue
		}
		raw = append(raw, omittedIntervalsInRange(from-1, through+1, combined)...)
	}
	rendered, err := renderOmissionNoticesForIntervals(ctx, recall, mergeOmissionIntervals(raw), len(unparseable) > 0)
	if err != nil {
		return nil, err
	}
	if len(rendered) > 0 && hasAuthority {
		rendered[0] = preserveAuthorityNoticePrefix(authorityCarrier, rendered[0])
	}
	return append(rendered, unparseable...), nil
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

func omissionNoticeForRecall(ctx context.Context, recall bool, id string, from, through int64) (*api.Message, error) {
	text, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, recall), guidance.CompactionContinuationRecordRef, map[string]any{
		"level": messageview.ContinuationLevelReferences, "through_ord": through, "omitted_from_ord": from, "omitted_through_ord": through,
	})
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, RequestAssembly: requestframe.State{
			Role:              requestframe.HistoryCoverage,
			OmittedFromOrd:    from,
			OmittedThroughOrd: through,
		}, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		HostSignalID: formatOmissionSignal(from, through), ContextPinned: true, Content: text,
	}, nil
}

func omissionFallbackNoticeForRecall(ctx context.Context, recall bool, id string, coveredThroughOrd int64) (*api.Message, error) {
	vars := map[string]any{"level": messageview.ContinuationLevelReferences}
	if coveredThroughOrd > 0 {
		vars["through_ord"] = coveredThroughOrd
	}
	text, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, recall), guidance.CompactionContinuationRecordRef, vars)
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		ContextPinned: true, Content: text,
	}, nil
}
