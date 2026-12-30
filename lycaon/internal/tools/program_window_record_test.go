package tools

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

func TestMatchesWholeDocumentWindow(t *testing.T) {
	// Each file, with the lines of the same text under other endings.
	for name, tc := range map[string]struct {
		content string
		lines   []string
		others  [][]string
	}{
		"lf":               {"a\nb\nc\n", []string{"a", "b", "c"}, [][]string{{"a\r", "b\r", "c\r"}}},
		"crlf":             {"a\r\nb\r\nc\r\n", []string{"a\r", "b\r", "c\r"}, [][]string{{"a\r", "b", "c\r"}}},
		"mixed":            {"a\r\nb\nc\r\n", []string{"a\r", "b", "c\r"}, [][]string{{"a\r", "b\r", "c\r"}}},
		"no last line end": {"a\r\nb\r\nc", []string{"a\r", "b\r", "c"}, [][]string{{"a\r", "b\r", "c\r"}}},
	} {
		t.Run(name, func(t *testing.T) {
			doc := EditorDocumentText{ID: "d1", Revision: 1, Text: "a\nb\nc"}
			if name != "no last line end" {
				doc.Text += "\n"
			}
			documents := &commandDraftReader{doc: doc, content: tc.content}
			matches := func(lines []string, start, end int) bool {
				body := ""
				if lines != nil {
					body = hostmarker.FormatNumberedLines(lines, 1)
				}
				return MatchesWholeDocumentWindow(t.Context(), documents, "fixture-project", doc, start, end, body)
			}
			if text := []string{"a", "b", "c"}; !matches(tc.lines, 1, 3) || !matches(text, 1, 3) {
				t.Error("the whole file was not recognised")
			}
			if matches(tc.lines, 2, 3) || matches(tc.lines, 1, 2) || matches(nil, 1, 3) {
				t.Error("a part was taken for the whole file")
			}
			for _, other := range tc.others {
				if matches(other, 1, 3) {
					t.Errorf("%q was taken for this file", other)
				}
			}
		})
	}
}
