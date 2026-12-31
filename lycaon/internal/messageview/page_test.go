package messageview

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTranscriptPageByteBudgetKeepsTheRequestedEdge(t *testing.T) {
	rows := make([]api.Message, 100)
	for i := range rows {
		rows[i] = api.Message{Ord: int64(i + 1), Content: strings.Repeat("x", 16000)}
	}
	for _, forward := range []bool{false, true} {
		var encodedOrds []int64
		page, err := BoundTranscriptPage(api.SessionTranscriptPage{Messages: rows}, forward, func(ord int64) (string, error) {
			encodedOrds = append(encodedOrds, ord)
			return fmt.Sprintf("ord:%d", ord), nil
		})
		testutil.FailErr(t, "bound transcript page", err)
		if len(page.Messages) <= 1 || len(page.Messages) >= len(rows) {
			t.Fatalf("window size=%d, want 1 < kept < %d", len(page.Messages), len(rows))
		}
		if len(encodedOrds) != 1 {
			t.Fatalf("encoded cursor count = %d, want 1", len(encodedOrds))
		}
		if forward {
			lastOrd := page.Messages[len(page.Messages)-1].Ord
			wantCursor := fmt.Sprintf("ord:%d", lastOrd)
			if page.Messages[0].Ord != 1 || lastOrd != int64(len(page.Messages)) {
				t.Fatalf("forward window = [%d..%d], want [1..%d]", page.Messages[0].Ord, lastOrd, len(page.Messages))
			}
			if encodedOrds[0] != lastOrd || page.AfterCursor != wantCursor || page.BeforeCursor != "" {
				t.Fatalf("forward cursor = (%q, before=%q, ord=%d), want (%q, before='', ord=%d)",
					page.AfterCursor, page.BeforeCursor, encodedOrds[0], wantCursor, lastOrd)
			}
		} else {
			firstOrd := page.Messages[0].Ord
			lastOrd := page.Messages[len(page.Messages)-1].Ord
			wantFirst := int64(100 - len(page.Messages) + 1)
			wantCursor := fmt.Sprintf("ord:%d", firstOrd)
			if lastOrd != 100 || firstOrd != wantFirst {
				t.Fatalf("backward window = [%d..%d], want [%d..100]", firstOrd, lastOrd, wantFirst)
			}
			if encodedOrds[0] != firstOrd || page.BeforeCursor != wantCursor || page.AfterCursor != "" {
				t.Fatalf("backward cursor = (%q, after=%q, ord=%d), want (%q, after='', ord=%d)",
					page.BeforeCursor, page.AfterCursor, encodedOrds[0], wantCursor, firstOrd)
			}
		}
	}

	t.Run("oversized first row is still admitted atomically", func(t *testing.T) {
		oversized := []api.Message{
			{Ord: 10, Content: strings.Repeat("a", TranscriptPageBytes+1024)},
			{Ord: 20, Content: strings.Repeat("b", TranscriptPageBytes+1024)},
		}
		for _, forward := range []bool{false, true} {
			page, err := BoundTranscriptPage(api.SessionTranscriptPage{Messages: oversized}, forward, func(ord int64) (string, error) {
				return fmt.Sprintf("ord:%d", ord), nil
			})
			testutil.FailErr(t, "bound oversized page", err)
			if len(page.Messages) != 1 {
				t.Fatalf("forward=%v kept=%d, want 1 atomic row", forward, len(page.Messages))
			}
			if forward {
				if page.Messages[0].Ord != 10 || page.AfterCursor != "ord:10" || page.BeforeCursor != "" {
					t.Fatalf("forward oversized = (ord=%d after=%q before=%q)", page.Messages[0].Ord, page.AfterCursor, page.BeforeCursor)
				}
			} else {
				if page.Messages[0].Ord != 20 || page.BeforeCursor != "ord:20" || page.AfterCursor != "" {
					t.Fatalf("backward oversized = (ord=%d before=%q after=%q)", page.Messages[0].Ord, page.BeforeCursor, page.AfterCursor)
				}
			}
		}
	})
}
