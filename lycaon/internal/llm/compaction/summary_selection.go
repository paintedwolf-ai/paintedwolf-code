package compaction

import (
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tokenest"
)

// continuationSummaryTokens is the part of a record's budget that summary
// items may fill. The rest names sources and says how to read them.
func continuationSummaryTokens(window int) int {
	return ContinuationRenderBudget(window) * 3 / 4
}

type summaryItemRef struct{ list, index int }

// summaryItemMarkup is the list marker and line break around a shown item.
const summaryItemMarkup = 3

func (s *compactionSummary) lists() [3]*[]messageview.ContinuationSummaryItem {
	return [3]*[]messageview.ContinuationSummaryItem{&s.Facts, &s.Completed, &s.Reacquire}
}

// summaryItemOrder lists items in the order they earn their room: first one
// item of every page, then the further items of each page, newest page first.
// Any prefix of it therefore spans the whole covered history. An item that
// several pages stated stands for each of them.
func summaryItemOrder(summary compactionSummary) []summaryItemRef {
	pages := make(map[messageview.ContinuationSummaryPage][][]summaryItemRef)
	var keys []messageview.ContinuationSummaryPage
	for list, items := range summary.lists() {
		rank := make(map[messageview.ContinuationSummaryPage]int)
		for index, item := range *items {
			for _, key := range item.Pages() {
				if _, ok := pages[key]; !ok {
					keys = append(keys, key)
				}
				for len(pages[key]) <= rank[key] {
					pages[key] = append(pages[key], nil)
				}
				pages[key][rank[key]] = append(pages[key][rank[key]], summaryItemRef{list: list, index: index})
				rank[key]++
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].StartOrd != keys[j].StartOrd {
			return keys[i].StartOrd < keys[j].StartOrd
		}
		return keys[i].PageID < keys[j].PageID
	})
	var order []summaryItemRef
	taken := make(map[summaryItemRef]bool)
	take := func(ref summaryItemRef) {
		if !taken[ref] {
			taken[ref] = true
			order = append(order, ref)
		}
	}
	for _, page := range spreadOrder(len(keys)) {
		ranks := pages[keys[page]]
		stated := slices.ContainsFunc(ranks, func(refs []summaryItemRef) bool {
			return slices.ContainsFunc(refs, func(ref summaryItemRef) bool { return taken[ref] })
		})
		if !stated {
			take(ranks[0][0])
		}
	}
	for rank, found := 0, true; found; rank++ {
		found = false
		for page := len(keys) - 1; page >= 0; page-- {
			ranks := pages[keys[page]]
			if rank >= len(ranks) {
				continue
			}
			found = true
			for _, ref := range ranks[rank] {
				take(ref)
			}
		}
	}
	return order
}

// spreadOrder orders 0..n-1 so that every prefix is spread over the range and
// starts with both ends.
func spreadOrder(n int) []int {
	if n <= 0 {
		return nil
	}
	order := []int{0}
	if n > 1 {
		order = append(order, n-1)
	}
	for spans := [][2]int{{0, n - 1}}; len(spans) > 0; spans = spans[1:] {
		low, high := spans[0][0], spans[0][1]
		if high-low < 2 {
			continue
		}
		mid := low + (high-low)/2
		order = append(order, mid)
		spans = append(spans, [2]int{low, mid}, [2]int{mid, high})
	}
	return order
}

// withSummaryItems keeps only the chosen items, in their recorded order.
func withSummaryItems(summary compactionSummary, chosen []summaryItemRef) compactionSummary {
	keep := make(map[summaryItemRef]bool, len(chosen))
	for _, ref := range chosen {
		keep[ref] = true
	}
	for list, items := range summary.lists() {
		var kept []messageview.ContinuationSummaryItem
		for index, item := range *items {
			if keep[summaryItemRef{list: list, index: index}] {
				kept = append(kept, item)
			}
		}
		*items = kept
	}
	return summary
}

// boundSummary keeps the items that fit tokens. Pages give up their further
// items before any page gives up its last one. Only texts count: a reader never
// gets the pages an item rests on.
func boundSummary(summary compactionSummary, tokens int) compactionSummary {
	order := summaryItemOrder(summary)
	lists := summary.lists()
	used := 0
	for count, ref := range order {
		used += len((*lists[ref.list])[ref.index].Text) + summaryItemMarkup
		if tokenest.FromUnitCount(used, tokenest.DefaultDivisor) > tokens {
			return withSummaryItems(summary, order[:count])
		}
	}
	return summary
}
