package compaction

import (
	"context"
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// WithoutOutdatedPages returns record after the given covered rows changed.
// Every item that rests on a page that read one of them is dropped. The rows of
// that page, and of a page this leaves without an item, wait for a new summary.
func (c *SimpleCompactor) WithoutOutdatedPages(ctx context.Context, record *messageview.Continuation, changed []api.Message, readAfter func(context.Context, int64, int64, int) ([]api.Message, int64, error)) (*messageview.Continuation, error) {
	record = messageview.CloneContinuation(record)
	known := make(map[string]messageview.ContinuationSource, len(record.Sources))
	for _, source := range record.Sources {
		known[source.MessageID] = source
	}
	summary := priorSummary(record)
	outdated := dropOutdatedItems(&summary, changed, known)
	reread := make(map[string]api.Message)
	for _, row := range changed {
		if row.Ord <= record.ThroughOrd {
			reread[row.ID] = row
		}
	}
	for page := range outdated {
		rows, err := readSpan(ctx, page, readAfter)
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

func readByPage(source messageview.ContinuationSource, page messageview.ContinuationSummaryPage) bool {
	for _, id := range source.SummaryPages {
		if id == page.PageID {
			return true
		}
	}
	return len(source.SummaryPages) == 0 && !source.IsPendingReference()
}

// dropOutdatedItems removes the items that rest on a page that read a changed
// row, and names the pages to read again.
func dropOutdatedItems(summary *compactionSummary, changed []api.Message, known map[string]messageview.ContinuationSource) map[messageview.ContinuationSummaryPage]bool {
	outdated := make(map[messageview.ContinuationSummaryPage]bool)
	readChanged := func(page messageview.ContinuationSummaryPage) bool {
		return slices.ContainsFunc(changed, func(row api.Message) bool {
			if row.Ord < page.StartOrd || row.Ord > page.EndOrd {
				return false
			}
			source, ok := known[row.ID]
			return !ok || readByPage(source, page)
		})
	}
	stated := make(map[messageview.ContinuationSummaryPage]bool)
	var dropped []messageview.ContinuationSummaryItem
	for _, items := range summary.lists() {
		var kept []messageview.ContinuationSummaryItem
		for _, item := range *items {
			pages := item.Pages()
			if slices.ContainsFunc(pages, readChanged) {
				dropped = append(dropped, item)
				continue
			}
			kept = append(kept, item)
			for _, page := range pages {
				stated[page] = true
			}
		}
		*items = kept
	}
	for _, item := range dropped {
		for _, page := range item.Pages() {
			if !stated[page] {
				outdated[page] = true
			}
		}
	}
	return outdated
}

func readSpan(ctx context.Context, page messageview.ContinuationSummaryPage, readAfter func(context.Context, int64, int64, int) ([]api.Message, int64, error)) ([]api.Message, error) {
	var rows []api.Message
	for cursor := page.StartOrd - 1; ; {
		read, next, err := readAfter(ctx, cursor, page.EndOrd, messageview.MaxCompactionRows)
		if err != nil {
			return nil, err
		}
		rows = append(rows, read...)
		if next == 0 || len(read) == 0 {
			return rows, nil
		}
		cursor = read[len(read)-1].Ord
	}
}
