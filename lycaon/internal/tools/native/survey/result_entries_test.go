package survey

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The entry count is read from the result object, whatever text follows it.
func TestResultEntriesCountTheResultObject(t *testing.T) {
	for n := range 4 {
		grep := grepResponse{Distribution: []grepDirCount{{Dir: "a", Count: 99}}}
		find := findResponse{TotalResults: 99}
		for i := range n {
			grep.Matches = append(grep.Matches, grepMatch{Path: "a.go", Line: i + 1, Content: "1: x"})
			find.Results = append(find.Results, findResult{Path: "a.go"})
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
