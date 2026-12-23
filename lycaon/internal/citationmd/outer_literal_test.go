package citationmd

import (
	"strings"
	"testing"
)

func TestInOuterLiteralZone(t *testing.T) {
	cases := []struct {
		name   string
		source string
		needle string
		want   bool
	}{
		{
			name:   "plain control line",
			source: "[repair-note: tok123]\nUpdated text [read#1].",
			needle: "[repair-note: tok123]",
			want:   false,
		},
		{
			name:   "plain control line after blank lines",
			source: "\n\n[repair-note: tok123]\nUpdated text [read#1].",
			needle: "[repair-note: tok123]",
			want:   false,
		},
		{
			name:   "fenced code block",
			source: "```\n[repair-note: tok123]\nUpdated text.\n```",
			needle: "[repair-note: tok123]",
			want:   true,
		},
		{
			name:   "whole-response markdown fence is still outer literal",
			source: "```markdown\n[repair-note: tok123]\nUpdated text.\n```",
			needle: "[repair-note: tok123]",
			want:   true,
		},
		{
			name:   "tilde fenced code block",
			source: "~~~\n[repair-note: tok123]\n~~~",
			needle: "[repair-note: tok123]",
			want:   true,
		},
		{
			name:   "indented code block",
			source: "    [repair-note: tok123]\n    Updated text.",
			needle: "[repair-note: tok123]",
			want:   true,
		},
		{
			name:   "inline code span",
			source: "`[repair-note: tok123]`\nUpdated text.",
			needle: "[repair-note: tok123]",
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := strings.Index(tc.source, tc.needle)
			if start < 0 {
				t.Fatalf("needle %q not found in %q", tc.needle, tc.source)
			}
			got := InOuterLiteralZone(tc.source, start, start+len(tc.needle))
			if got != tc.want {
				t.Fatalf("InOuterLiteralZone(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
