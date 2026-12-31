package contract

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repomap"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/odvcencio/gotreesitter/grammars"
)

type definitionLanguageFixture struct {
	language string
	source   string
}

// fixtureProject is a project with one root at this path.
type fixtureProject string

func (fixtureProject) SourceID() string    { return "project" }
func (fixtureProject) WorkspaceID() string { return "workspace" }
func (p fixtureProject) SourceRoots() []projectroot.RootRef {
	return []projectroot.RootRef{{ID: "root", Path: string(p)}}
}

// Serial fixtures avoid competing grammar initialization within parser deadlines.
func TestSourceDefinitionSupportedLanguageMatrix(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	fixtures := readDefinitionLanguageFixtures(t, filepath.Join(
		root,
		"lycaon",
		"internal",
		"structrewrite",
		"language_matrix_test.go",
	))
	if len(fixtures) != len(filekind.SupportedLanguages()) {
		t.Fatalf("definition fixtures = %d, supported languages = %d", len(fixtures), len(filekind.SupportedLanguages()))
	}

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
