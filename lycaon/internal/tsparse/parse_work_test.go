//go:build !race

package tsparse

import (
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/testutil"
)

// What a parse reads grows with its text and not with the square of it, also
// where the text is damaged and long runs of it say nothing.
func TestWorkGrowsWithTheText(t *testing.T) {
	const length = 1 << 13
	blanks := map[string]string{"lines": "\n", "spaces": " ", "tabs": "\t", "indented lines": "\n    ", "spaced lines": " \n\t\n"}
	around := map[string][2]string{
		"alone":        {"", ""},
		"behind text":  {"a: b: c\n", ""},
		"behind a tag": {"<p <b\n", ""},
		"in a block":   {"x = ((((\n{ [", "\n}}}} ]]]] <<<< @@@@\n"},
	}
	for _, entry := range grammars.AllLanguages() {
		t.Run(entry.Name, func(t *testing.T) {
			t.Parallel()
			lang := entry.Language()
			var steps, doubled uint64 = 1, 0
			var shape string
			for blank, unit := range blanks {
				for place, text := range around {
					work := func(n int) uint64 {
						parser := gotreesitter.NewParser(lang)
						tree, err := parser.Parse([]byte(text[0] + strings.Repeat(unit, n/len(unit)) + text[1]))
						testutil.FailErr(t, "parse", err)
						tree.Release()
						return parser.WorkSteps()
					}
					small, large := work(length), work(2*length)
					if large*steps > doubled*small {
						steps, doubled, shape = small, large, blank+" "+place
					}
					if large > 5*small/2+length {
						t.Errorf("%s %s: %d steps, and %d for twice the text", blank, place, small, large)
					}
				}
			}
			t.Logf("grows most with %s: %d steps, and %d for twice the text", shape, steps, doubled)
		})
	}
}
