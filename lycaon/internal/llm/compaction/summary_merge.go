package compaction

import (
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
)

type summaryOrdRange struct {
	startOrd int64
	endOrd   int64
}

func stampSummaryRange(summary compactionSummary, ordRange summaryOrdRange) compactionSummary {
	stamp := func(items []messageview.ContinuationSummaryItem) []messageview.ContinuationSummaryItem {
		if len(items) == 0 {
			return nil
		}
		out := make([]messageview.ContinuationSummaryItem, len(items))
		for i, item := range items {
			item.StartOrd = ordRange.startOrd
			item.EndOrd = ordRange.endOrd
			out[i] = item
		}
		return out
	}
	summary.Facts = stamp(summary.Facts)
	summary.Completed = stamp(summary.Completed)
	summary.Reacquire = stamp(summary.Reacquire)
	return summary
}

func appendSummaryPage(summary, page compactionSummary) compactionSummary {
	summary.Facts = appendSummaryItems(summary.Facts, page.Facts, 16)
	summary.Completed = appendSummaryItems(summary.Completed, page.Completed, 10)
	summary.Reacquire = appendSummaryItems(summary.Reacquire, page.Reacquire, 16)
	summary.SourceContext = sourceref.Merge(summary.SourceContext, page.SourceContext)
	return summary
}

// appendSummaryItems keeps the newest items up to limit. Duplicates keep their
// newest position and page range.
func appendSummaryItems(accepted, page []messageview.ContinuationSummaryItem, limit int) []messageview.ContinuationSummaryItem {
	if limit <= 0 {
		return nil
	}
	rev := make([]messageview.ContinuationSummaryItem, 0, min(limit, len(accepted)+len(page)))
	seen := make(map[string]struct{}, min(limit, len(accepted)+len(page)))
	for _, clues := range [][]messageview.ContinuationSummaryItem{page, accepted} {
		for i := len(clues) - 1; i >= 0; i-- {
			if len(rev) == limit {
				break
			}
			item := clues[i]
			if _, ok := seen[item.Text]; ok {
				continue
			}
			seen[item.Text] = struct{}{}
			rev = append(rev, item)
		}
		if len(rev) == limit {
			break
		}
	}
	slices.Reverse(rev)
	return rev
}

func tailSummaryItems(items []messageview.ContinuationSummaryItem, limit int) []messageview.ContinuationSummaryItem {
	if limit <= 0 || len(items) == 0 {
		return nil
	}
	if len(items) <= limit {
		return append([]messageview.ContinuationSummaryItem(nil), items...)
	}
	return append([]messageview.ContinuationSummaryItem(nil), items[len(items)-limit:]...)
}

type summaryCluePayload struct {
	Facts     []string `json:"facts"`
	Completed []string `json:"completed"`
	Reacquire []string `json:"reacquire"`
}

func summaryCluesJSON(summary messageview.ContinuationSummary) ([]byte, error) {
	return json.Marshal(summaryCluePayload{
		Facts:     summaryItemTextsOrEmpty(summary.Facts),
		Completed: summaryItemTextsOrEmpty(summary.Completed),
		Reacquire: summaryItemTextsOrEmpty(summary.Reacquire),
	})
}

// synthesisContext preserves the page budget when a long accepted record is reused,
// passing the newest items that fit.
func synthesisContext(record *messageview.Continuation, budget int) *messageview.Continuation {
	if record == nil {
		return nil
	}
	prior := priorSummary(record)
	for limit := 16; limit > 0; limit-- {
		clues := messageview.ContinuationSummary{
			Facts:     tailSummaryItems(prior.Facts, limit),
			Completed: tailSummaryItems(prior.Completed, limit),
			Reacquire: tailSummaryItems(prior.Reacquire, limit),
		}
		raw, _ := summaryCluesJSON(clues) //nolint:errchkjson // Clues contain only strings.
		if tokenest.FromUnitCount(len(raw), tokenest.DefaultDivisor) <= budget {
			return &messageview.Continuation{Summary: clues}
		}
	}
	return nil
}

func survivingSummaryRanges(summary compactionSummary) map[summaryOrdRange]struct{} {
	ranges := make(map[summaryOrdRange]struct{})
	for _, list := range [][]messageview.ContinuationSummaryItem{summary.Facts, summary.Completed, summary.Reacquire} {
		for _, item := range list {
			ranges[summaryOrdRange{startOrd: item.StartOrd, endOrd: item.EndOrd}] = struct{}{}
		}
	}
	return ranges
}

func ordCoveredBySummary(ord int64, summary compactionSummary) bool {
	for _, list := range [][]messageview.ContinuationSummaryItem{summary.Facts, summary.Completed, summary.Reacquire} {
		for _, item := range list {
			if ord >= item.StartOrd && ord <= item.EndOrd {
				return true
			}
		}
	}
	return false
}

func reconcilePriorSourceDispositions(sources []messageview.ContinuationSource, currentIDs map[string]struct{}, summary compactionSummary) {
	for i := range sources {
		if _, isCurrent := currentIDs[sources[i].MessageID]; isCurrent {
			continue
		}
		if sources[i].Disposition != "reference" && !ordCoveredBySummary(sources[i].Ord, summary) {
			sources[i].Disposition = "reference"
		}
	}
}
