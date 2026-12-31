package oarcopy

import "testing"

func TestParserCopyFactsUseOnlyTypedKinds(t *testing.T) {
	allKinds := []string{
		"unclosed_quote",
		"unclosed_heredoc",
		"expected_closer",
		"expected_following",
		"utf8_bom",
		"nul_byte",
		"invalid_utf8",
	}
	for _, kind := range append(append([]string(nil), allKinds...), "unknown", "") {
		for _, expectedQuote := range []string{"'", `"`, ""} {
			facts := FactsFromData(map[string]any{
				"parser_kind":     kind,
				"reason":          "unclosed_quote",
				"parser_message":  "unclosed_quote",
				"parser_expected": expectedQuote,
			})
			for _, candidate := range allKinds {
				want := candidate == kind
				got, _ := facts["paintedwolf.parser_"+candidate].(bool)
				if got != want {
					t.Fatalf("kind %q quote %q: paintedwolf.parser_%s = %v, want %v (facts=%#v)", kind, expectedQuote, candidate, got, want, facts)
				}
			}
			wantSingleQuote := expectedQuote == "'"
			gotSingleQuote, _ := facts["paintedwolf.parser_single_quote"].(bool)
			if gotSingleQuote != wantSingleQuote {
				t.Fatalf("kind %q quote %q: paintedwolf.parser_single_quote = %v, want %v", kind, expectedQuote, gotSingleQuote, wantSingleQuote)
			}
		}
	}
}
