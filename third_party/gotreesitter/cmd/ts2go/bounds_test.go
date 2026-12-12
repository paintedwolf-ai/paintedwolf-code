package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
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
		if _, err := parseLexCaseBlock("ACCEPT_TOKEN(sym_huge); END_STATE();", enums, nil); !errors.Is(err, errValueOutOfRange) {
			t.Fatalf("parseLexCaseBlock(65536) err = %v, want errValueOutOfRange", err)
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

func TestValidGrammarIdentityPreserved(t *testing.T) {
	t.Parallel()

	g, err := ExtractGrammar(miniParserC)
	if err != nil {
		t.Fatalf("ExtractGrammar(miniParserC) failed: %v", err)
	}
	lang, err := BuildLanguage(g)
	if err != nil {
		t.Fatalf("BuildLanguage failed: %v", err)
	}

	blob, err := EncodeLanguageBlob(lang)
	if err != nil {
		t.Fatalf("EncodeLanguageBlob failed: %v", err)
	}
	decoded, err := gotreesitter.DecodeLanguageBlob(blob)
	if err != nil {
		t.Fatalf("DecodeLanguageBlob failed: %v", err)
	}

	wantSymbolNames := []string{"end", "{", "}", "number", "document", "object"}
	wantFieldNames := []string{"", "key", "value"}
	wantParseTable := [][]uint16{
		{0, 3, 0, 4, 0, 0},
		{1, 0, 0, 0, 0, 0},
	}
	wantFieldMapEntries := []gotreesitter.FieldMapEntry{
		{FieldID: 1, ChildIndex: 0, Inherited: false},
		{FieldID: 2, ChildIndex: 1, Inherited: true},
	}

	for _, check := range []struct {
		label string
		l     *gotreesitter.Language
	}{
		{"built", lang},
		{"decoded", decoded},
	} {
		if check.l.Name != "test_lang" {
			t.Fatalf("%s Name = %q, want %q", check.label, check.l.Name, "test_lang")
		}
		if check.l.SymbolCount != 6 || check.l.TokenCount != 4 || check.l.StateCount != 5 ||
			check.l.LargeStateCount != 2 || check.l.FieldCount != 2 || check.l.ProductionIDCount != 2 {
			t.Fatalf("%s counts = (sym=%d tok=%d state=%d large=%d field=%d prod=%d), want (6,4,5,2,2,2)",
				check.label, check.l.SymbolCount, check.l.TokenCount, check.l.StateCount,
				check.l.LargeStateCount, check.l.FieldCount, check.l.ProductionIDCount)
		}
		if !reflect.DeepEqual(check.l.SymbolNames, wantSymbolNames) {
			t.Fatalf("%s SymbolNames = %v, want %v", check.label, check.l.SymbolNames, wantSymbolNames)
		}
		if !reflect.DeepEqual(check.l.FieldNames, wantFieldNames) {
			t.Fatalf("%s FieldNames = %v, want %v", check.label, check.l.FieldNames, wantFieldNames)
		}
		if !reflect.DeepEqual(check.l.ParseTable, wantParseTable) {
			t.Fatalf("%s ParseTable = %v, want %v", check.label, check.l.ParseTable, wantParseTable)
		}
		if !reflect.DeepEqual(check.l.FieldMapEntries, wantFieldMapEntries) {
			t.Fatalf("%s FieldMapEntries = %+v, want %+v", check.label, check.l.FieldMapEntries, wantFieldMapEntries)
		}
		if len(check.l.LexModes) != 5 {
			t.Fatalf("%s len(LexModes) = %d, want 5", check.label, len(check.l.LexModes))
		}
	}

	code := GenerateEmbeddedGo(g, "grammars", "test_lang.bin")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "test_lang.go", code, 0)
	if err != nil {
		t.Fatalf("GenerateEmbeddedGo produced invalid Go: %v\n%s", err, code)
	}
	if file.Name.Name != "grammars" {
		t.Fatalf("generated package = %q, want %q", file.Name.Name, "grammars")
	}
	foundExport := false
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "TestLangLanguage" && fn.Recv == nil {
			foundExport = true
		}
	}
	if !foundExport {
		t.Fatalf("generated Go wrapper missing exported TestLangLanguage:\n%s", code)
	}
	if !strings.Contains(code, `loadEmbeddedLanguage("test_lang.bin")`) {
		t.Fatalf("generated Go wrapper missing blob loader call:\n%s", code)
	}
}
