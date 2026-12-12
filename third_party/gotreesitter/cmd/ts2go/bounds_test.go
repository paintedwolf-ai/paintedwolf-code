package main

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildLanguageRejectsOutOfRangeFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		mutate    func(*ExtractedGrammar)
		wantField string
	}{
		{
			name:      "negative production id count",
			mutate:    func(g *ExtractedGrammar) { g.ProductionIDCount = -1 },
			wantField: "production_id_count",
		},
		{
			name: "field map child index overflow uint8",
			mutate: func(g *ExtractedGrammar) {
				g.FieldMapEntries = []FieldMapEntry{{FieldID: 1, ChildIndex: 256}}
			},
			wantField: "child_index",
		},
		{
			name: "lex mode state overflow uint16",
			mutate: func(g *ExtractedGrammar) {
				g.LexModes = []LexModeEntry{{LexState: 65536}}
			},
			wantField: "lex_state",
		},
		{
			name: "lex mode external state overflow uint16",
			mutate: func(g *ExtractedGrammar) {
				g.LexModes = []LexModeEntry{{ExternalLexState: 65536}}
			},
			wantField: "external_lex_state",
		},
		{
			name: "lex mode reserved word set overflow uint16",
			mutate: func(g *ExtractedGrammar) {
				g.LexModes = []LexModeEntry{{ReservedWordSetID: 65536}}
			},
			wantField: "reserved_word_set_id",
		},
		{
			name:      "max reserved word set size overflow uint16",
			mutate:    func(g *ExtractedGrammar) { g.MaxReservedWordSetSize = 65536 },
			wantField: "max_reserved_word_set_size",
		},
		{
			name:      "metadata major version overflow uint8",
			mutate:    func(g *ExtractedGrammar) { g.LanguageMetadataMajor = 256 },
			wantField: "metadata.major_version",
		},
		{
			name:      "metadata minor version overflow uint8",
			mutate:    func(g *ExtractedGrammar) { g.LanguageMetadataMinor = 256 },
			wantField: "metadata.minor_version",
		},
		{
			name:      "metadata patch version overflow uint8",
			mutate:    func(g *ExtractedGrammar) { g.LanguageMetadataPatch = 256 },
			wantField: "metadata.patch_version",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := &ExtractedGrammar{Name: "test", SymbolCount: 2, StateCount: 2}
			tc.mutate(g)
			_, err := BuildLanguage(g)
			if !errors.Is(err, errValueOutOfRange) || !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("BuildLanguage() err = %v, want errValueOutOfRange naming %q", err, tc.wantField)
			}
		})
	}
}

func TestParseAndExtractBounds(t *testing.T) {
	t.Parallel()

	t.Run("parseUint16List rejects overflow and accepts max uint16", func(t *testing.T) {
		t.Parallel()
		vals, err := parseUint16List("0, 65535")
		if err != nil || len(vals) != 2 || vals[0] != 0 || vals[1] != 65535 {
			t.Fatalf("parseUint16List valid = (%v, %v)", vals, err)
		}
		if _, err := parseUint16List("65536"); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("parseUint16List(65536) err = %v, want errValueOutOfRange", err)
		}
	})

	t.Run("parseSmallParseTableValues rejects uint16 overflow", func(t *testing.T) {
		t.Parallel()
		if _, err := parseSmallParseTableValues("[0] = ACTIONS(65536),", nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("ACTIONS(65536) err = %v, want errValueOutOfRange", err)
		}
		if _, err := parseSmallParseTableValues("[0] = 65536,", nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("plain 65536 err = %v, want errValueOutOfRange", err)
		}
	})

	t.Run("parseIndexedSymbolArray rejects uint16 overflow", func(t *testing.T) {
		t.Parallel()
		if _, err := parseIndexedSymbolArray("external_symbols", "[0] = 65536,", 1, nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("indexed 65536 err = %v, want errValueOutOfRange", err)
		}
		if _, err := parseIndexedSymbolArray("external_symbols", "65536,", 1, nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("sequential 65536 err = %v, want errValueOutOfRange", err)
		}
	})

	t.Run("lex DFA rejects out-of-range accept and keyword capture symbols", func(t *testing.T) {
		t.Parallel()
		enums := map[string]int{"sym_huge": 65536}
		if _, _, err := extractKeywordCaptureToken(".keyword_capture_token = sym_huge,", enums); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("extractKeywordCaptureToken(65536) err = %v, want errValueOutOfRange", err)
		}
		if _, err := parseLexStateBlock("ACCEPT_TOKEN(sym_huge); END_STATE();", enums, nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("parseLexStateBlock(65536) err = %v, want errValueOutOfRange", err)
		}
	})

	t.Run("unescapeCString validates Unicode scalar and byte ranges", func(t *testing.T) {
		t.Parallel()
		if got := unescapeCString(`\U0001F600\u0041\u{1F600}\x41\101`); got != "😀A😀AA" {
			t.Fatalf("valid escapes = %q, want %q", got, "😀A😀AA")
		}
		// Out-of-range escapes must not silently narrow/wrap into valid runes or bytes.
		for _, bad := range []string{`\U00110000`, `\UFFFFFFFF`, `\u{110000}`, `\uD800`, `\x1FF`, `\777`} {
			if got := unescapeCString(bad); got != bad {
				t.Fatalf("unescapeCString(%q) = %q, want verbatim %q", bad, got, bad)
			}
		}
	})
}
