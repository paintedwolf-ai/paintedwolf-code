package secretcap_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testsecret"
)

func TestAValueOfSeveralLinesNeedsItsOwnLine(t *testing.T) {
	fixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
	put := func(value string) string {
		return fixture.Put(t, "placed "+strconv.Quote(value), value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	}
	line, lines, returns, null := put("one-line-value-7Qm"), put("first-line-7Qm\nsecond-line"), put("first-line-7Qm\r\nsecond-line"), put("null-\x00-value-7Qm")
	resolution := fixture.Resolve(t, map[string]any{"a": line, "b": lines, "c": returns, "d": null})
	const fragment, whole, open = secretcap.TextFragment, secretcap.WholeText, secretcap.TextAfterOpenLine
	for _, tc := range []struct {
		name, text string
		place      secretcap.TextPlace
		want       *secretcap.Misplacement
	}{
		{"one line inside a line", "KEY=" + line + " # note", fragment, nil},
		{"alone in a whole text", lines, whole, nil},
		{"alone with its line feed", lines + "\n", whole, nil},
		{"between lines", "a\n" + lines + "\nb\n", whole, nil},
		{"between lines that end with a return", "a\r\n" + returns + "\r\nb", whole, nil},
		{"between the lines of a fragment", "a\n" + lines + "\nb", fragment, nil},
		{"after an open line, on a line of its own", "\n" + lines, open, nil},
		{"alone in a fragment", lines, fragment, &secretcap.Misplacement{Line: 1, Text: lines}},
		{"behind a name", "a\nKEY=" + lines + "\n", whole, &secretcap.Misplacement{Line: 2, Text: "KEY=" + lines}},
		{"before a note", lines + " # note", whole, &secretcap.Misplacement{Line: 1, Text: lines + " # note"}},
		{"indented", "key: |\n  " + returns + "\r\n", whole, &secretcap.Misplacement{Line: 2, Text: "  " + returns}},
		{"at once after an open line", lines + "\n", open, &secretcap.Misplacement{Line: 1, Text: lines, OpenLine: true}},
		{"behind a name after an open line", "KEY=" + lines, open, &secretcap.Misplacement{Line: 1, Text: "KEY=" + lines}},
		{"two references on one line", lines + line, whole, &secretcap.Misplacement{Line: 1, Text: lines + line}},
		{"a zero byte", null, whole, &secretcap.Misplacement{Line: 1, Text: null, Null: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arguments := map[string]any{"operations": []any{map[string]any{"text": tc.text}}}
			got := resolution.Misplaced(arguments, tc.place)
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("misplacement = %+v, want %+v", got, tc.want)
			}
			if got == nil {
				written, err := resolution.Substitute(tc.text)
				if err != nil || strings.Contains(written, "paintedwolf-secret") {
					t.Fatalf("the accepted text was not written: %v", err)
				}
			}
		})
	}
}
