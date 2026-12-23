package survey

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The entry count is read from the result object, whatever text follows it.
func TestResultEntriesCountTheResultObject(t *testing.T) {
	for n := range 4 {
		matches := make([]map[string]any, 0, n)
		results := make([]map[string]any, 0, n)
		for i := range n {
			matches = append(matches, map[string]any{"path": "a.go", "line": i + 1, "content": "1: x"})
			results = append(results, map[string]any{"path": "a.go"})
		}
		grep := map[string]any{
			"distribution": []map[string]any{{"dir": "a", "count": 99}},
			"matches":      matches,
		}
		find := map[string]any{
			"total_results": 99,
			"results":       results,
		}
		for _, suffix := range []string{"", "\n\nCode: X\n3: not a match"} {
			for name, tc := range map[string]struct {
				page   any
				decode func(string) (int, bool)
			}{"grep": {grep, GrepResultEntries}, "find": {find, FindResultEntries}} {
				raw, err := json.Marshal(tc.page)
				testutil.FailErr(t, "json.Marshal failed", err)
				if got, ok := tc.decode(string(raw) + suffix); !ok || got != n {
					t.Errorf("%s with %d entries, suffix %q: %d, %v", name, n, suffix, got, ok)
				}
				if _, ok := tc.decode("1: x\n" + string(raw)); ok {
					t.Errorf("%s: text before the result object decoded", name)
				}
			}
		}
	}
}
