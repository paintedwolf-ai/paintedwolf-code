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

func stampSummaryPage(summary compactionSummary, ordRange summaryOrdRange, pageID uint64) compactionSummary {
	stamp := func(items []messageview.ContinuationSummaryItem) []messageview.ContinuationSummaryItem {
		if len(items) == 0 {
			return nil
		}
		out := make([]messageview.ContinuationSummaryItem, len(items))
		for i, item := range items {
			item.StartOrd = ordRange.startOrd
			item.EndOrd = ordRange.endOrd
			item.PageID = pageID
			out[i] = item
		}
		return out
	}
	summary.Facts = stamp(summary.Facts)
	summary.Completed = stamp(summary.Completed)
	summary.Reacquire = stamp(summary.Reacquire)
	return summary
}

// appendSummaryPage adds a page's items and keeps the whole within tokens.
func appendSummaryPage(summary, page compactionSummary, tokens int) compactionSummary {
	summary.Facts = mergeSummaryItems(summary.Facts, page.Facts)
	summary.Completed = mergeSummaryItems(summary.Completed, page.Completed)
	summary.Reacquire = mergeSummaryItems(summary.Reacquire, page.Reacquire)
	summary.SourceContext = sourceref.Merge(summary.SourceContext, page.SourceContext)
	return boundSummary(summary, tokens)
}

// mergeSummaryItems appends a page. A repeated item keeps its newest position
// and rests on every page that stated it.
func mergeSummaryItems(accepted, page []messageview.ContinuationSummaryItem) []messageview.ContinuationSummaryItem {
	all := append(append([]messageview.ContinuationSummaryItem(nil), accepted...), page...)
	seen := make(map[string]int, len(all))
	kept := all[:0:0]
	for i := len(all) - 1; i >= 0; i-- {
		if newest, ok := seen[all[i].Text]; ok {
			kept[newest] = kept[newest].RestingAlsoOn(all[i].Pages())
			continue
		}
		seen[all[i].Text] = len(kept)
		kept = append(kept, all[i])
	}
	slices.Reverse(kept)
	return kept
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

// synthesisContext passes the accepted items that fit the page's share of
// earlier findings.
func synthesisContext(record *messageview.Continuation, budget int) *messageview.Continuation {
	if record == nil {
		return nil
	}
	prior := priorSummary(record)
	order := summaryItemOrder(prior)
	for count := len(order); count > 0; count-- {
		clues := summaryRecord(withSummaryItems(prior, order[:count]))
		raw, err := summaryCluesJSON(clues)
		if err != nil {
			continue
		}
		if tokenest.FromUnitCount(len(raw), tokenest.DefaultDivisor) <= budget {
			return &messageview.Continuation{Summary: clues}
		}
	}
	return nil
}

func survivingSummaryPageIDs(summary compactionSummary) map[uint64]struct{} {
	pages := make(map[uint64]struct{})
	for _, list := range [][]messageview.ContinuationSummaryItem{summary.Facts, summary.Completed, summary.Reacquire} {
		for _, item := range list {
			for _, page := range item.Pages() {
				if page.PageID > 0 {
					pages[page.PageID] = struct{}{}
				}
			}
		}
	}
	return pages
}

func ordCoveredBySummary(ord int64, summary compactionSummary) bool {
	for _, list := range [][]messageview.ContinuationSummaryItem{summary.Facts, summary.Completed, summary.Reacquire} {
		for _, item := range list {
			for _, page := range item.Pages() {
				if ord >= page.StartOrd && ord <= page.EndOrd {
					return true
				}
			}
		}
	}
	return false
}

// reconcileSourceDispositions recomputes each source's disposition and bounded
// surviving page set against the surviving summary items.
func reconcileSourceDispositions(sources []messageview.ContinuationSource, summary compactionSummary) []bool {
	survivingPages := survivingSummaryPageIDs(summary)
	evicted := make([]bool, len(sources))
	for i := range sources {
		if sources[i].IsTerminalReference() {
			continue
		}
		if len(sources[i].SummaryPages) > 0 {
			kept := make([]uint64, 0, len(sources[i].SummaryPages))
			for _, pageID := range sources[i].SummaryPages {
				if _, ok := survivingPages[pageID]; ok {
					kept = append(kept, pageID)
				} else {
					evicted[i] = true
				}
			}
			if evicted[i] {
				sources[i].SummaryComplete = false
			}
			if len(kept) == 0 {
				sources[i].SummaryPages = nil
				sources[i].SummaryComplete = false
				sources[i].SummaryEvicted = true
				sources[i].Disposition = messageview.ContinuationSourceReference
			} else {
				sources[i].SummaryPages = kept
				sources[i].SummaryEvicted = false
				if sources[i].SummaryComplete {
					sources[i].Disposition = messageview.ContinuationSourceSummary
				} else {
					sources[i].Disposition = messageview.ContinuationSourcePartialSummary
				}
			}
			continue
		}
		if sources[i].Disposition != messageview.ContinuationSourceReference && !ordCoveredBySummary(sources[i].Ord, summary) {
			sources[i].Disposition = messageview.ContinuationSourceReference
			sources[i].SummaryEvicted = true
			evicted[i] = true
		}
	}
	return evicted
}
