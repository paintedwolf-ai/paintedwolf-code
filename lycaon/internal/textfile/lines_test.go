package textfile

import (
	"slices"
	"testing"
)

func TestSplitAndCountAgreeOnLines(t *testing.T) {
	for text, want := range map[string][]string{
		"":       nil,
		"\n":     {""},
		"\n\n":   {"", ""},
		"a\nb":   {"a", "b"},
		"a\nb\n": {"a", "b"},
		"a\n\n":  {"a", ""},
	} {
		if got := SplitLines(text); !slices.Equal(got, want) {
			t.Errorf("SplitLines(%q) = %q, want %q", text, got, want)
		}
		if got := CountLines(text); got != len(want) {
			t.Errorf("CountLines(%q) = %d, want %d", text, got, len(want))
		}
		for cut := range len(text) + 1 {
			var counter LineCounter
			counter.Add([]byte(text[:cut]))
			counter.Add([]byte(text[cut:]))
			if got := counter.Lines(); got != int64(len(want)) {
				t.Errorf("%q in parts at %d has %d lines, want %d", text, cut, got, len(want))
			}
		}
	}
}
