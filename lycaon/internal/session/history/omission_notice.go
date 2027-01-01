package history

import (
	"context"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// omissionSignalPrefix starts the HostSignalID of a request's history omission
// notice. formatOmissionSignal is its only formatter.
const omissionSignalPrefix = "history-omission:"

// turnReach is what the reader of this text can call. History loaded outside a
// request has no reader yet; fitting renders its notices again for one.
func turnReach(ctx context.Context) toolreach.Request {
	if req := toolreach.FromContext(ctx); req.Known() {
		return req
	}
	return toolreach.Offered(nil)
}

// historyReadable reports whether the reader can get back what this session said
// and saw, so a body left out of the request can still be read.
func historyReadable(ctx context.Context) bool {
	return turnReach(ctx).ReadsHistory()
}

func formatOmissionSignal(from, through int64) string {
	if from <= 0 || through < from {
		return ""
	}
	return omissionSignalPrefix + strconv.FormatInt(from, 10) + ":" + strconv.FormatInt(through, 10)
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

// historySource is the stored history a request's cuts are measured against.
type historySource struct {
	// spans are the ordinals of actual rows, since history may have been rewound.
	spans []modelcall.HistoryOmissionInterval
	// unsent are the ordinals of stored rows no request carries, such as a note
	// published from an assistant message the request already holds. Leaving one
	// out loses nothing, so it never needs a notice.
	unsent []int64
	// reports are the ordinals of the workers' reports, in order.
	reports []int64
}

// newHistorySource reads the ordinals behind rows, the spans stored before them,
// the worker reports among both, and the rows of canonical that the request projection itself leaves out.
func newHistorySource(rows []api.Message, earlier store.EarlierMessages, canonical []api.Message) historySource {
	spans := disjointOmissionIntervals(rows, nil)
	for _, span := range earlier.Spans {
		spans = append(spans, modelcall.HistoryOmissionInterval{From: span.First, Through: span.Last})
	}
	for _, row := range rows {
		if from, through, ok := coverageNoticeInterval(row); ok {
			spans = append(spans, modelcall.HistoryOmissionInterval{From: from, Through: through})
		}
	}
	unsentSpans := disjointOmissionIntervals(canonical, api.FilterProviderPromptHistory(canonical))
	var unsent []int64
	for _, span := range unsentSpans {
		for ord := span.From; ord <= span.Through; ord++ {
			unsent = append(unsent, ord)
		}
	}
	return historySource{
		spans: modelcall.MergeOmissionIntervals(append(spans, unsentSpans...)), unsent: unsent,
		reports: reportOrds(rows, earlier.ReportOrds),
	}
}

// reportOrds lists the ordinals of the workers' reports among rows, behind their
// omission notices and in known, in order.
func reportOrds(rows []api.Message, known []int64) []int64 {
	ords := slices.Clone(known)
	for _, row := range rows {
		ords = append(ords, row.RequestAssembly.OmittedReportOrds...)
		if row.WorkerSummary != nil && row.Ord > 0 {
			ords = append(ords, row.Ord)
		}
	}
	slices.Sort(ords)
	return slices.Compact(ords)
}

// ordsWithin is the part of the ordered ords from from through through.
func ordsWithin(ords []int64, from, through int64) []int64 {
	first, _ := slices.BinarySearch(ords, from)
	next, _ := slices.BinarySearch(ords, through+1)
	return ords[first:next]
}

// omitted intersects cuts with the stored rows and drops an interval that holds
// only unsent ones. The cuts are ordered and disjoint.
func (s historySource) omitted(cuts []modelcall.HistoryOmissionInterval) []modelcall.HistoryOmissionInterval {
	var omitted []modelcall.HistoryOmissionInterval
	stored := s.spans
	for len(stored) > 0 && len(cuts) > 0 {
		row, cut := stored[0], cuts[0]
		from, through := max(row.From, cut.From), min(row.Through, cut.Through)
		if from <= through && !s.allUnsent(from, through) {
			omitted = append(omitted, modelcall.HistoryOmissionInterval{From: from, Through: through})
		}
		if row.Through <= cut.Through {
			stored = stored[1:]
		} else {
			cuts = cuts[1:]
		}
	}
	return omitted
}

func (s historySource) allUnsent(from, through int64) bool {
	return int64(len(ordsWithin(s.unsent, from, through))) == through-from+1
}

func tailOmissionNotices(ctx context.Context, snap store.HistorySnapshot, covered, oldest int64, retained []api.Message) ([]api.Message, error) {
	return omissionNoticesInSourceRange(ctx, newHistorySource(snap.Canonical, snap.Earlier, snap.Canonical), covered, oldest, retained)
}

func omissionNoticesInSourceRange(ctx context.Context, source historySource, covered, oldest int64, retained []api.Message) ([]api.Message, error) {
	intervals := source.omitted(omittedIntervalsInRange(covered, oldest, retained))
	return renderOmissionNoticesForIntervals(ctx, intervals, source.reports, false)
}

func renderOmissionNoticesForIntervals(ctx context.Context, intervals []modelcall.HistoryOmissionInterval, reports []int64, reserveBareID bool) ([]api.Message, error) {
	if len(intervals) == 0 {
		return nil, nil
	}
	out := make([]api.Message, 0, len(intervals))
	for i, iv := range intervals {
		id := historyCoverageNoticeIDForInterval(iv, !reserveBareID && i == len(intervals)-1)
		notice, err := omissionNotice(ctx, id, iv.From, iv.Through, ordsWithin(reports, iv.From, iv.Through))
		if err != nil {
			return nil, err
		}
		if notice != nil {
			out = append(out, *notice)
		}
	}
	return out, nil
}

// coverageNoticeInterval returns the structured inclusive [from, through]
// ordinal interval carried on a history coverage frame.
func coverageNoticeInterval(msg api.Message) (int64, int64, bool) {
	if msg.RequestAssembly.OmittedFromOrd > 0 && msg.RequestAssembly.OmittedThroughOrd >= msg.RequestAssembly.OmittedFromOrd {
		return msg.RequestAssembly.OmittedFromOrd, msg.RequestAssembly.OmittedThroughOrd, true
	}
	return 0, 0, false
}

// postViewOmissionNotices recomputes truthful post-adoption omission notices
// from pre-adoption notices after view adoption: parseable notices are clipped
// strictly above covered, split around retained rows in combined, and
// re-rendered (preserving any ContentSourceAuthorityNotice prefix once on the
// first rendered notice); unparseable notices are kept verbatim so request
// fitting can recover coordinates or fall back safely.
func postViewOmissionNotices(ctx context.Context, notices []api.Message, covered int64, combined []api.Message) ([]api.Message, error) {
	var (
		raw              []modelcall.HistoryOmissionInterval
		unparseable      []api.Message
		authorityCarrier api.Message
		hasAuthority     bool
	)
	for _, n := range notices {
		from, through, ok := coverageNoticeInterval(n)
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
	rendered, err := renderOmissionNoticesForIntervals(ctx, modelcall.MergeOmissionIntervals(raw), reportOrds(notices, nil), len(unparseable) > 0)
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
		if _, through, ok := coverageNoticeInterval(notice); ok {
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

func omissionNotice(ctx context.Context, id string, from, through int64, reports []int64) (*api.Message, error) {
	text, err := guidance.RenderGuidanceWithReach(ctx, turnReach(ctx), guidance.CompactionContinuationRecordRef, map[string]any{
		"level": messageview.ContinuationLevelReferences, "through_ord": through, "omitted_from_ord": from, "omitted_through_ord": through,
		"omitted_reports": len(reports),
	})
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, RequestAssembly: requestframe.State{
			Role:              requestframe.HistoryCoverage,
			OmittedFromOrd:    from,
			OmittedThroughOrd: through,
			OmittedReportOrds: reports,
		}, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		HostSignalID: formatOmissionSignal(from, through), ContextPinned: true, Content: text,
	}, nil
}

func omissionFallbackNotice(ctx context.Context, id string, coveredThroughOrd int64) (*api.Message, error) {
	vars := map[string]any{"level": messageview.ContinuationLevelReferences}
	if coveredThroughOrd > 0 {
		vars["through_ord"] = coveredThroughOrd
	}
	text, err := guidance.RenderGuidanceWithReach(ctx, turnReach(ctx), guidance.CompactionContinuationRecordRef, vars)
	if err != nil {
		return nil, err
	}
	return &api.Message{
		ID: id, RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		ContextPinned: true, Content: text,
	}, nil
}
