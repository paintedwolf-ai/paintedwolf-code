package contract

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/odvcencio/gotreesitter/grammars"
)

type definitionLanguageFixture struct {
	language string
	source   string
}

// fixtureProject is a project with one root at this path.
type fixtureProject string

func (fixtureProject) SourceID() string                     { return "project" }
func (fixtureProject) WorkspaceID() string                  { return "workspace" }
func (fixtureProject) BranchForRoot(string) sourcebranch.ID { return sourcebranch.Trunk }
func (p fixtureProject) SourceRoots() []projectroot.RootRef {
	return []projectroot.RootRef{{ID: "root", Path: string(p)}}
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
			project := fixtureProject(t.TempDir())
			name := definitionFixtureFilename(t, fixture.language)
			contractcheck.FailErr(t, "write fixture", os.WriteFile(filepath.Join(string(project), name), []byte(fixture.source), 0o600))
			symbols, err := projectsource.SourceSymbolsForContent(t.Context(), name, []byte(fixture.source))
			contractcheck.FailErr(t, "project supported-language symbols", err)
			outlineGot := make(map[string]struct{}, len(symbols))
			for _, symbol := range symbols {
				outlineGot[definitionLocationKey(symbol.Name, symbol.Line)] = struct{}{}
			}
			declared := projectsource.ReadSourceDeclarations(t.Context(), project, project.SourceRoots()[0].ID, name)
			if declared.Problem != "" {
				t.Fatalf("read supported-language declarations: %s", declared.Problem)
			}
			got := make(map[string]struct{}, len(declared.Symbols))
			for _, symbol := range declared.Symbols {
				got[definitionLocationKey(symbol.Name, symbol.Line)] = struct{}{}
			}
			// Under a name that says nothing, only a first line can make it code.
			stated := grammars.DetectLanguageByShebang(strings.SplitN(fixture.source, "\n", 2)[0]) != nil
			contractcheck.FailErr(t, "write unnamed", os.WriteFile(filepath.Join(string(project), "notes"), []byte(fixture.source), 0o600))
			live := projectsource.ReadSourceDeclarations(t.Context(), project, project.SourceRoots()[0].ID, "notes")
			indexed := projectsource.DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "notes", []byte(fixture.source))
			if !stated && (len(live.Symbols) > 0 || live.Problem != "" || indexed.Supported) {
				t.Errorf("a file that does not say its language is read as code: %+v and %+v", live.Symbols, indexed)
			}
			for _, span := range spans {
				key := definitionLocationKey(span.Name, span.StartRow+1)
				if _, exists := outlineGot[key]; !exists {
					t.Fatalf("editor navigation dropped %q at line %d (definition kind %q)",
						span.Name, span.StartRow+1, span.Kind)
				}
				category, known := projectsource.SymbolKindOf(span.Kind)
				if known && category != projectsource.SourceSymbolKindHeading {
					if _, exists := got[key]; !exists {
						t.Fatalf("declaration reading dropped %q at line %d (definition kind %q)",
							span.Name, span.StartRow+1, span.Kind)
					}
				}
			}
		})
	}
}

// TestDeclarationInventoryCoversEverySupportedLanguage enforces the systemic
// invariant that DefaultDeclarationExtractor extracts the exact multiset of
// non-heading source symbols (preserving name, kind, line, and multiplicity)
// in a single shared parse for every supported language discovered from
// filekind.SupportedLanguages(), while excluding synthetic headings.
func TestDeclarationInventoryCoversEverySupportedLanguage(t *testing.T) {
	fixtures := loadSupportedLanguageFixtures(t)
	ext := projectsource.DefaultDeclarationExtractor()

	type declKey struct {
		name string
		kind string
		line int
	}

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
		wantCounts := map[declKey]int{}
		for _, sym := range symbols {
			if sym.Kind == projectsource.SourceSymbolKindHeading || strings.TrimSpace(sym.Name) == "" || sym.Line < 1 {
				continue
			}
			wantCounts[declKey{name: strings.TrimSpace(sym.Name), kind: string(sym.Kind), line: sym.Line}]++
		}

		op := uuid.NewString()
		opCtx := workcount.Operation(t.Context(), op)
		extracted := ext.ExtractDeclarations(opCtx, filename, src)
		if extracted.Err != nil {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations failed (supported=%v err=%v)",
				fixture.language, extracted.Supported, extracted.Err))
			continue
		}
		if len(wantCounts) == 0 {
			if len(extracted.Declarations) != 0 {
				violations = append(violations, fmt.Sprintf("%s: heading-only fixture yielded %d declarations", fixture.language, len(extracted.Declarations)))
			}
			continue
		}
		if !extracted.Supported {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations failed (supported=%v err=%v)",
				fixture.language, extracted.Supported, extracted.Err))
			continue
		}
		maxParses := int64(1)
		switch fixture.language {
		case "vue", "svelte", "astro", "html":
			// Page languages parse the outer document plus one embedded script.
			maxParses = 2
		}
		if parses := tsparsetest.Total(op); parses > maxParses {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations ran %d tree-sitter parses, want <= %d (shared parse reuse)",
				fixture.language, parses, maxParses))
		}

		gotCounts := map[declKey]int{}
		for _, decl := range extracted.Declarations {
			if decl.Kind == string(projectsource.SourceSymbolKindHeading) {
				violations = append(violations, fmt.Sprintf("%s: synthetic heading %q leaked into declarations", fixture.language, decl.Name))
			}
			gotCounts[declKey{name: strings.TrimSpace(decl.Name), kind: decl.Kind, line: decl.Line}]++
		}
		declLanguages++
		if len(extracted.Declarations) == 0 {
			violations = append(violations, fmt.Sprintf("%s: ExtractDeclarations returned 0 declarations, want %d distinct keys", fixture.language, len(wantCounts)))
			continue
		}
		for key, wantN := range wantCounts {
			if gotN := gotCounts[key]; gotN != wantN {
				violations = append(violations, fmt.Sprintf("%s: declaration %+v count = %d, want %d", fixture.language, key, gotN, wantN))
			}
		}
		for key, gotN := range gotCounts {
			if _, expected := wantCounts[key]; !expected {
				violations = append(violations, fmt.Sprintf("%s: unexpected extra declaration %+v (count=%d)", fixture.language, key, gotN))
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
