package compaction

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// WithoutOutdatedPages returns record after the given covered rows changed. The
// items of every page that read one of them are dropped and that page's rows
// wait for a new summary; the items of all other pages stay.
func (c *SimpleCompactor) WithoutOutdatedPages(ctx context.Context, record *messageview.Continuation, changed []api.Message, readAfter func(context.Context, int64, int64, int) ([]api.Message, int64, error)) (*messageview.Continuation, error) {
	record = messageview.CloneContinuation(record)
	known := make(map[string]messageview.ContinuationSource, len(record.Sources))
	for _, source := range record.Sources {
		known[source.MessageID] = source
	}
	outdated := outdatedPages(record, changed, known)
	reread := make(map[string]api.Message)
	for _, row := range changed {
		if row.Ord <= record.ThroughOrd {
			reread[row.ID] = row
		}
	}
	for page, span := range outdated {
		rows, err := readSpan(ctx, span, readAfter)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if source, ok := known[row.ID]; ok && !readByPage(source, page) {
				continue
			}
			reread[row.ID] = row
		}
	}
	summary := priorSummary(record)
	for _, items := range summary.lists() {
		var kept []messageview.ContinuationSummaryItem
		for _, item := range *items {
			if _, stale := outdated[pageKeyOf(item)]; !stale {
				kept = append(kept, item)
			}
		}
		*items = kept
	}
	rows := make([]api.Message, 0, len(reread))
	for _, row := range reread {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Ord < rows[j].Ord })
	pending, _, err := prepareContinuationSources(ContextMessagesFromAPI(api.FilterSummaryHistory(rows)))
	if err != nil {
		return nil, err
	}
	for i := range pending {
		if source, ok := known[pending[i].MessageID]; ok && pending[i].Command == "" {
			pending[i].Command = source.Command
		}
	}
	gap := prefixGapState{unreadGapOrd: record.UnsummarizedGapOrd}
	applyCoverage(record, mergeAllContinuationSources(record, pending), summary, gap, c.cfg.MaxContinuationSources)
	return record, nil
}

func pageKeyOf(item messageview.ContinuationSummaryItem) summaryPageKey {
	return summaryPageKey{startOrd: item.StartOrd, pageID: item.PageID}
}

func readByPage(source messageview.ContinuationSource, page summaryPageKey) bool {
	for _, id := range source.SummaryPages {
		if id == page.pageID {
			return true
		}
	}
	return len(source.SummaryPages) == 0 && !source.IsPendingReference()
}

// outdatedPages finds the pages with surviving items that read a changed row.
func outdatedPages(record *messageview.Continuation, changed []api.Message, known map[string]messageview.ContinuationSource) map[summaryPageKey]summaryOrdRange {
	summary := priorSummary(record)
	pages := make(map[summaryPageKey]summaryOrdRange)
	for _, items := range summary.lists() {
		for _, item := range *items {
			key := pageKeyOf(item)
			for _, row := range changed {
				if row.Ord < item.StartOrd || row.Ord > item.EndOrd {
					continue
				}
				if source, ok := known[row.ID]; !ok || readByPage(source, key) {
					pages[key] = summaryOrdRange{startOrd: item.StartOrd, endOrd: item.EndOrd}
				}
			}
		}
	}
	return pages
}

func readSpan(ctx context.Context, span summaryOrdRange, readAfter func(context.Context, int64, int64, int) ([]api.Message, int64, error)) ([]api.Message, error) {
	var rows []api.Message
	for cursor := span.startOrd - 1; ; {
		page, next, err := readAfter(ctx, cursor, span.endOrd, messageview.MaxCompactionRows)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if next == 0 || len(page) == 0 {
			return rows, nil
		}
		cursor = page[len(page)-1].Ord
	}
}
