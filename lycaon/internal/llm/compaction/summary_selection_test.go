package compaction

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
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

// A fact that several pages stated stands for all of them, and a change of a
// row under any of them outdates it.
func TestARepeatedFactRestsOnEveryPageThatStatedIt(t *testing.T) {
	const repeated = "the service listens on port 8080"
	page := func(id uint64, texts ...string) compactionSummary {
		return stampSummaryPage(compactionSummary{Facts: summaryItemsFromStrings(texts, 0, 0)}, summaryOrdRange{startOrd: int64(id), endOrd: int64(id)}, id)
	}
	source := func(id uint64) messageview.ContinuationSource {
		return messageview.ContinuationSource{MessageID: fmt.Sprintf("m%d", id), Ord: int64(id), SummaryPages: []uint64{id},
			SummaryComplete: true, Disposition: messageview.ContinuationSourceSummary}
	}
	var summary compactionSummary
	summary = appendSummaryPage(summary, page(1, repeated), 1000)
	summary = appendSummaryPage(summary, page(2, "own fact of page 2"), 1000)
	summary = appendSummaryPage(summary, page(3, repeated, "own fact of page 3"), 1000)
	summary = appendSummaryPage(summary, page(4, repeated), 1000)
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 32768, ThroughOrd: 4, SummaryThroughOrd: 4,
		Summary: summaryRecord(summary), Sources: []messageview.ContinuationSource{source(1), source(2), source(3), source(4)}}
	if shown := describeShown(record, priorSummary(record)); shown.UnsummarizedFromOrd != 0 || shown.SummaryThroughOrd != 4 {
		t.Fatalf("complete record names ordinals %d-%d as unsummarized", shown.UnsummarizedFromOrd, shown.UnsummarizedThroughOrd)
	}

	c := savingsCompactor(t, nil)
	rows := []api.Message{{ID: "m1", Ord: 1}, {ID: "m2", Ord: 2}, {ID: "m3", Ord: 3}, {ID: "m4", Ord: 4}}
	for i := range rows {
		rows[i].Role, rows[i].Content = api.MessageRoleAssistant, "recorded"
	}
	read := func(_ context.Context, after, through int64, _ int) ([]api.Message, int64, error) {
		return rows[after:through], 0, nil
	}
	for _, changed := range []int{0, 2, 3} {
		left, err := c.WithoutOutdatedPages(t.Context(), record, rows[changed:changed+1], read)
		testutil.FailErr(t, "drop what the change outdates", err)
		want := []string{"own fact of page 2", "own fact of page 3"}
		pending := map[string]bool{"m1": true, "m4": true}
		if changed == 2 {
			want, pending = want[:1], map[string]bool{"m1": true, "m3": true, "m4": true}
		}
		if got := summaryItemTexts(left.Summary.Facts); !slices.Equal(got, want) {
			t.Fatalf("after a change of %s: facts = %v, want %v", rows[changed].ID, got, want)
		}
		for _, src := range left.Sources {
			if src.IsPendingReference() != pending[src.MessageID] {
				t.Fatalf("after a change of %s: %s waits for a summary = %t", rows[changed].ID, src.MessageID, src.IsPendingReference())
			}
		}
	}
}
