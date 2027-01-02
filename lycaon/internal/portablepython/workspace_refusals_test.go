package portablepython

import (
	"fmt"
	"testing"
)

func TestDatabaseRefusalCollectorDeduplicatesAndBounds(t *testing.T) {
	t.Run("repeated-5000-times", func(t *testing.T) {
		var c databaseRefusalCollector
		for range 5000 {
			c.record(DatabaseRefusal{Code: "CODE_A", Text: "refusal A"})
		}
		entries, omitted, uncertain := c.snapshot()
		if len(entries) != 1 || entries[0].Code != "CODE_A" || entries[0].Count != 5000 || omitted != 0 || uncertain != 0 {
			t.Fatalf("snapshot = (%+v, omitted=%d, uncertain=%d), want 1 entry count=5000", entries, omitted, uncertain)
		}
	})

	t.Run("alternating-preserves-first-seen-order", func(t *testing.T) {
		var c databaseRefusalCollector
		for range 25 {
			c.record(DatabaseRefusal{Code: "CODE_A", Text: "refusal A"})
			c.record(DatabaseRefusal{Code: "CODE_B", Text: "refusal B"})
		}
		entries, omitted, _ := c.snapshot()
		if len(entries) != 2 || omitted != 0 {
			t.Fatalf("snapshot = (%+v, omitted=%d), want 2 entries", entries, omitted)
		}
		if entries[0].Text != "refusal A" || entries[0].Count != 25 || entries[1].Text != "refusal B" || entries[1].Count != 25 {
			t.Fatalf("entries = %+v, want [A:25, B:25]", entries)
		}
	})

	t.Run("distinct-exceeding-budget-caps-and-counts-omitted-distinct", func(t *testing.T) {
		c := databaseRefusalCollector{budget: 50}
		for i := range 10 {
			text := fmt.Sprintf("refusal-%02d-123456789", i) // 20 bytes each -> 2 fit in 50 bytes, 8 omitted
			c.record(DatabaseRefusal{Code: "CODE_X", Text: text, Uncertain: i >= 2})
			// Repeat each refusal to verify omitted distinct refusals are not double-counted.
			c.record(DatabaseRefusal{Code: "CODE_X", Text: text})
		}
		entries, omitted, uncertain := c.snapshot()
		if len(entries) != 2 || omitted != 8 || uncertain != 8 {
			t.Fatalf("snapshot = (len=%d, omitted=%d, uncertain=%d), want (2, 8, 8)", len(entries), omitted, uncertain)
		}
		if entries[0].Count != 2 || entries[1].Count != 2 {
			t.Fatalf("kept entries = %+v, want count=2 each", entries)
		}
	})
}
