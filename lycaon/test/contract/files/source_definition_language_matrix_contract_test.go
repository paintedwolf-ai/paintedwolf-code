package contract

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type definitionLanguageFixture struct {
	language string
	source   string
}

func loadSupportedLanguageFixtures(t *testing.T) []definitionLanguageFixture {
	t.Helper()
	supported := filekind.SupportedLanguages()
	if len(supported) == 0 {
		t.Fatal("filekind.SupportedLanguages() returned empty list")
	}
	root := contractcheck.RepoRoot(t)
	fixtures := readDefinitionLanguageFixtures(t, filepath.Join(
		root,
		"lycaon",
		"internal",
		"structrewrite",
		"language_matrix_test.go",
	))
	byLang := make(map[string]definitionLanguageFixture, len(fixtures))
	var violations []string
	for _, f := range fixtures {
		if _, dup := byLang[f.language]; dup {
			violations = append(violations, fmt.Sprintf("duplicate fixture for language %q", f.language))
		}
		byLang[f.language] = f
	}
	for _, lang := range supported {
		if _, ok := byLang[lang]; !ok {
			violations = append(violations, fmt.Sprintf("supported language %q missing from languageShapeMatrix", lang))
		}
	}
	for lang := range byLang {
		if !slices.Contains(supported, lang) {
			violations = append(violations, fmt.Sprintf("languageShapeMatrix fixture %q is not in filekind.SupportedLanguages()", lang))
		}
	}
	if len(violations) > 0 {
		slices.Sort(violations)
		t.Fatalf("supported-language fixture discovery mismatch:\n%s", strings.Join(violations, "\n"))
	}
	ordered := make([]definitionLanguageFixture, 0, len(supported))
	for _, lang := range supported {
		ordered = append(ordered, byLang[lang])
	}
	return ordered
}

// Serial fixtures avoid competing grammar initialization within parser deadlines.
func TestSourceDefinitionSupportedLanguageMatrix(t *testing.T) {
	fixtures := loadSupportedLanguageFixtures(t)

	for _, fixture := range fixtures {
		t.Run(fixture.language, func(t *testing.T) {
			spans, _, ok, err := repomap.DefinitionSpans(t.Context(), fixture.language, "", []byte(fixture.source))
			contractcheck.FailErr(t, "analyze supported-language definitions", err)
			if !ok || len(spans) == 0 {
				t.Fatalf("shared definition spans are empty for supported language %q", fixture.language)
			}
			symbols, err := projectsource.SourceSymbolsForContent(t.Context(),
				definitionFixtureFilename(t, fixture.language),
				[]byte(fixture.source),
			)
			contractcheck.FailErr(t, "project supported-language symbols", err)
			got := make(map[string]struct{}, len(symbols))
			for _, symbol := range symbols {
				got[definitionLocationKey(symbol.Name, symbol.Line)] = struct{}{}
			}
			for _, span := range spans {
				key := definitionLocationKey(span.Name, span.StartRow+1)
				if _, exists := got[key]; !exists {
					t.Fatalf("editor navigation dropped %q at line %d (definition kind %q)",
						span.Name, span.StartRow+1, span.Kind)
				}
			}
		})
	}
}

// TestDeclarationInventoryCoversEverySupportedLanguage enforces the systemic
// invariant that DefaultDeclarationExtractor extracts every non-heading source
// symbol in a single shared parse for every supported language discovered from
// filekind.SupportedLanguages(), while excluding synthetic headings.
func TestDeclarationInventoryCoversEverySupportedLanguage(t *testing.T) {
	fixtures := loadSupportedLanguageFixtures(t)
	ext := projectsource.DefaultDeclarationExtractor()

	var declLanguages int
	var violations []string
	for _, fixture := range fixtures {
		filename := definitionFixtureFilename(t, fixture.language)
		src := []byte(fixture.source)

		symbols, err := projectsource.SourceSymbolsForContent(t.Context(), filename, src)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: SourceSymbolsForContent error: %v", fixture.language, err))
			continue
		}
		var expected []projectsource.SourceSymbol
		for _, sym := range symbols {
			if sym.Kind == projectsource.SourceSymbolKindHeading || strings.TrimSpace(sym.Name) == "" || sym.Line < 1 {
				continue
			}
			expected = append(expected, sym)
		}

		op := uuid.NewString()
		opCtx := workcount.Operation(t.Context(), op)
		extracted := ext.ExtractDeclarations(opCtx, filename, src)
		if extracted.Err != nil || extracted.Partial || !extracted.Supported {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations failed (supported=%v partial=%v err=%v)",
				fixture.language, extracted.Supported, extracted.Partial, extracted.Err))
			continue
		}
		if parses := tsparsetest.Total(op); parses > 1 {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations ran %d tree-sitter parses, want <= 1 (shared parse reuse)",
				fixture.language, parses))
		}

		got := make(map[string]struct{}, len(extracted.Declarations))
		for _, decl := range extracted.Declarations {
			if decl.Kind == string(projectsource.SourceSymbolKindHeading) {
				violations = append(violations, fmt.Sprintf("%s: synthetic heading %q leaked into declarations", fixture.language, decl.Name))
			}
			got[definitionLocationKey(decl.Name, decl.Line)] = struct{}{}
		}
		if len(expected) == 0 {
			if len(extracted.Declarations) != 0 {
				violations = append(violations, fmt.Sprintf("%s: heading-only fixture yielded %d declarations", fixture.language, len(extracted.Declarations)))
			}
			continue
		}
		declLanguages++
		if len(extracted.Declarations) == 0 {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations returned 0 declarations, want >= %d", fixture.language, len(expected)))
			continue
		}
		for _, sym := range expected {
			key := definitionLocationKey(sym.Name, sym.Line)
			if _, exists := got[key]; !exists {
				violations = append(violations, fmt.Sprintf("%s: declaration extractor dropped %q at line %d (kind %q)",
					fixture.language, sym.Name, sym.Line, sym.Kind))
			}
		}
	}
	if declLanguages == 0 {
		t.Fatal("discovered 0 supported languages with non-heading declarations")
	}
	if len(violations) > 0 {
		t.Fatalf("supported-language declaration inventory violations:\n%s", strings.Join(violations, "\n"))
	}
}

// TestCachedTaggerParityCoversEverySupportedLanguage enforces that every
// supported language with a tree-sitter tags query projects every definition
// tag from gotreesitter.NewTagger through repomap.TagsFromBytesWithGrammar in
// a single parse.
func TestCachedTaggerParityCoversEverySupportedLanguage(t *testing.T) {
	fixtures := loadSupportedLanguageFixtures(t)
	var checked int
	var violations []string
	for _, fixture := range fixtures {
		entry := grammars.DetectLanguageByName(fixture.language)
		if entry == nil {
			violations = append(violations, fmt.Sprintf("%s: grammar not found", fixture.language))
			continue
		}
		q := grammars.ResolveTagsQuery(*entry)
		if strings.TrimSpace(q) == "" {
			continue
		}
		checked++
		filename := definitionFixtureFilename(t, fixture.language)
		src := []byte(fixture.source)
		op := uuid.NewString()
		opCtx := workcount.Operation(t.Context(), op)
		outcome, tree := repomap.TagsFromBytesWithGrammar(opCtx, filename, src, entry)
		if outcome.Failure != nil || tree == nil {
			violations = append(violations, fmt.Sprintf("%s: TagsFromBytesWithGrammar failed (tree=%v failure=%+v)", fixture.language, tree != nil, outcome.Failure))
			if tree != nil {
				tree.Release()
			}
			continue
		}
		if parses := tsparsetest.Total(op); parses != 1 {
			violations = append(violations, fmt.Sprintf("%s: TagsFromBytesWithGrammar ran %d parses, want 1", fixture.language, parses))
		}
		tg, err := gotreesitter.NewTagger(entry.Language(), q)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: NewTagger failed: %v", fixture.language, err))
			tree.Release()
			continue
		}
		want := tg.TagTree(tree)
		tree.Release()

		got := make(map[string]struct{}, len(outcome.Tags))
		for _, tag := range outcome.Tags {
			got[definitionLocationKey(tag.Name, tag.Line)] = struct{}{}
		}
		for _, w := range want {
			if !strings.HasPrefix(w.Kind, "definition.") || strings.TrimSpace(w.Name) == "" {
				continue
			}
			line := int(w.Range.StartPoint.Row) + 1
			key := definitionLocationKey(w.Name, line)
			if _, exists := got[key]; !exists {
				violations = append(violations, fmt.Sprintf("%s: cached tagger dropped definition %q at line %d (kind %q)",
					fixture.language, w.Name, line, w.Kind))
			}
		}
	}
	if checked == 0 {
		t.Fatal("discovered 0 supported languages with a tags query")
	}
	if len(violations) > 0 {
		t.Fatalf("supported-language tagger parity violations:\n%s", strings.Join(violations, "\n"))
	}
}

func readDefinitionLanguageFixtures(t *testing.T, path string) []definitionLanguageFixture {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	contractcheck.FailErr(t, "parse supported-language matrix", err)

	var fixtures []definitionLanguageFixture
	ast.Inspect(parsed, func(node ast.Node) bool {
		values, ok := node.(*ast.ValueSpec)
		if !ok || len(values.Names) != 1 || values.Names[0].Name != "languageShapeMatrix" || len(values.Values) != 1 {
			return true
		}
		matrix, ok := values.Values[0].(*ast.CompositeLit)
		if !ok {
			return false
		}
		for _, element := range matrix.Elts {
			entry, ok := element.(*ast.CompositeLit)
			if !ok || len(entry.Elts) < 2 {
				continue
			}
			languageLiteral, languageOK := entry.Elts[0].(*ast.BasicLit)
			sourceLiteral, sourceOK := entry.Elts[1].(*ast.BasicLit)
			if !languageOK || !sourceOK {
				continue
			}
			language, languageErr := strconv.Unquote(languageLiteral.Value)
			source, sourceErr := strconv.Unquote(sourceLiteral.Value)
			if languageErr != nil || sourceErr != nil {
				continue
			}
			fixtures = append(fixtures, definitionLanguageFixture{language: language, source: source})
		}
		return false
	})
	if len(fixtures) == 0 {
		t.Fatal("supported-language matrix contained no fixtures")
	}
	return fixtures
}

func definitionFixtureFilename(t *testing.T, language string) string {
	t.Helper()
	if language == "dockerfile" {
		return "Dockerfile"
	}
	entry := grammars.DetectLanguageByName(language)
	if entry == nil || len(entry.Extensions) == 0 {
		t.Fatalf("supported language %q has no filename extension", language)
	}
	return "fixture" + entry.Extensions[0]
}

func definitionLocationKey(name string, line int) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(name), line)
}
