package compaction

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
)

func pagedSummary(pages, perPage int) compactionSummary {
	var summary compactionSummary
	for page := 1; page <= pages; page++ {
		next := compactionSummary{}
		for item := range perPage {
			next.Facts = append(next.Facts, messageview.ContinuationSummaryItem{
				Text:     fmt.Sprintf("page-%02d-item-%d %s", page, item, strings.Repeat("detail ", 12)),
				StartOrd: int64(page*10 - 9), EndOrd: int64(page * 10), PageID: uint64(page),
			})
		}
		summary = appendSummaryPage(summary, next, continuationSummaryTokens(32768))
	}
	return summary
}

func TestEveryPageKeepsAFactBeforeAnyPageKeepsMore(t *testing.T) {
	summary := pagedSummary(20, 8)
	perPage := make(map[uint64]int)
	size := 0
	for _, item := range summary.Facts {
		perPage[item.PageID]++
		size += len(item.Text) + summaryItemMarkup
	}
	if len(perPage) != 20 || len(summary.Facts) == 20*8 {
		t.Fatalf("stored %d facts of %d pages; want a bounded part of all 20", len(summary.Facts), len(perPage))
	}
	if got := tokenest.FromUnitCount(size, tokenest.DefaultDivisor); got > continuationSummaryTokens(32768) {
		t.Fatalf("stored facts take %d tokens", got)
	}
}

// Whatever the room, a page is either shown or inside the range named as
// having no summary, and no fact left out counts as shown.
func TestCoverageIsStatedFromTheFactsShown(t *testing.T) {
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 32768, ThroughOrd: 200,
		SummaryThroughOrd: 200, Summary: summaryRecord(pagedSummary(20, 8))}
	partial := false
	for tokens := 200; tokens <= 4096; tokens += 100 {
		display := continuationDisplayFor(record, messageview.ContinuationLevelCompact)
		text, err := display.fit(t.Context(), tokens)
		testutil.FailErr(t, "render record", err)
		if text == "" {
			continue
		}
		shown := make(map[uint64]bool)
		stated := compactionSummary{}
		for _, item := range record.Summary.Facts {
			if strings.Contains(text, strings.TrimSpace(item.Text)) {
				shown[item.PageID] = true
				stated.Facts = append(stated.Facts, item)
			}
		}
		stated = describeShown(record, stated)
		for _, item := range record.Summary.Facts {
			named := item.StartOrd >= stated.UnsummarizedFromOrd && item.EndOrd <= stated.UnsummarizedThroughOrd
			if !shown[item.PageID] && !named {
				t.Fatalf("%d tokens: page %d is neither shown nor named", tokens, item.PageID)
			}
		}
		if from := stated.UnsummarizedFromOrd; from > 0 {
			partial = true
			if !strings.Contains(text, fmt.Sprint(from)) || !strings.Contains(text, fmt.Sprint(stated.UnsummarizedThroughOrd)) {
				t.Fatalf("%d tokens: the text does not carry the range %d-%d", tokens, from, stated.UnsummarizedThroughOrd)
			}
		}
	}
	if !partial {
		t.Fatal("no size left a page out")
	}
}
