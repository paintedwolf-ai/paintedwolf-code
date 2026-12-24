package repomap

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestTaggerCacheConcurrentTag(t *testing.T) {
	fixtures := []struct{ language, source string }{
		{"go", "package p\nfunc Run() {}\n"},
		{"python", "def run():\n    return 1\n"},
		{"typescript", "function run() { return 1; }\n"},
	}
	cache := &taggerCache{}
	for _, fixture := range fixtures {
		entry := grammars.DetectLanguageByName(fixture.language)
		parsed := cache.tag(t.Context(), *entry, []byte(fixture.source))
		if parsed.failure != nil || parsed.noTagger || len(parsed.facts.Tags) == 0 {
			t.Fatalf("initialize %s tagger: %+v", fixture.language, parsed)
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		for _, fixture := range fixtures {
			wg.Add(1)
			go func() {
				defer wg.Done()
				entry := grammars.DetectLanguageByName(fixture.language)
				parsed := cache.tag(t.Context(), *entry, []byte(fixture.source))
				if parsed.failure != nil || parsed.noTagger || len(parsed.facts.Tags) == 0 {
					t.Errorf("concurrent %s tag: %+v", fixture.language, parsed)
				}
			}()
		}
	}
	wg.Wait()
}

func TestTaggerInitializationFailuresRemainVisible(t *testing.T) {
	entry := *grammars.DetectLanguageByName("go")
	entry.Name = "tag-query-diagnostic"
	entry.TagsQuery = "(no_such_node) @definition.function"
	cache := &taggerCache{}
	for range 2 {
		parsed := cache.tag(t.Context(), entry, []byte("package p\n"))
		if parsed.noTagger || parsed.failure == nil || parsed.failure.Reason != "tagger_configuration" || parsed.failure.Detail == "" {
			t.Fatalf("tag query failure became an unsupported grammar: %+v", parsed)
		}
	}
	entry.Name = "grammar-initialization-diagnostic"
	entry.Language = func() *gotreesitter.Language { panic("grammar initialization failed") }
	parsed := cache.tag(t.Context(), entry, []byte("package p\n"))
	if parsed.failure == nil || parsed.failure.Reason != "panic" || parsed.failure.SourceBytes != 10 || parsed.failure.Detail == "" {
		t.Fatalf("grammar panic lost its source diagnostics: %+v", parsed)
	}

	emptyQueryEntry := grammars.LangEntry{
		Name:     "empty-tags-query-diagnostic",
		Language: func() *gotreesitter.Language { return &gotreesitter.Language{} },
	}
	emptyParsed := cache.tag(t.Context(), emptyQueryEntry, []byte("package p\n"))
	if !emptyParsed.noTagger || emptyParsed.failure != nil {
		t.Fatalf("empty tags query should report noTagger without failure: %+v", emptyParsed)
	}
}

type supportedTaggerFixture struct {
	language string
	source   string
}

func loadSupportedTaggerFixtures(t *testing.T) []supportedTaggerFixture {
	t.Helper()
	supported := filekind.SupportedLanguages()
	if len(supported) == 0 {
		t.Fatal("filekind.SupportedLanguages() returned empty list")
	}
	matrixPath := filepath.Join("..", "structrewrite", "language_matrix_test.go")
	parsed, err := parser.ParseFile(token.NewFileSet(), matrixPath, nil, 0)
	if err != nil {
		t.Fatalf("parse supported-language matrix %s: %v", matrixPath, err)
	}
	byLang := map[string]string{}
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
			langLit, langOK := entry.Elts[0].(*ast.BasicLit)
			srcLit, srcOK := entry.Elts[1].(*ast.BasicLit)
			if !langOK || !srcOK {
				continue
			}
			lang, langErr := strconv.Unquote(langLit.Value)
			src, srcErr := strconv.Unquote(srcLit.Value)
			if langErr != nil || srcErr != nil {
				continue
			}
			byLang[lang] = src
		}
		return false
	})
	var missing []string
	fixtures := make([]supportedTaggerFixture, 0, len(supported))
	for _, lang := range supported {
		src, ok := byLang[lang]
		if !ok {
			missing = append(missing, lang)
			continue
		}
		fixtures = append(fixtures, supportedTaggerFixture{language: lang, source: src})
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		t.Fatalf("supported languages missing from languageShapeMatrix: %v", missing)
	}
	return fixtures
}

// TestCachedQueryMatchesGotreesitterTaggerParity enforces direct equality
// between taggerCache.tagWithOptions and gotreesitter.NewTagger.TagTree across
// every supported language with a non-empty tags query (plus CSS), checking
// exact tag name, kind, range, order, and multiplicity and rejecting vacuous
// empty reference tag lists.
func TestCachedQueryMatchesGotreesitterTaggerParity(t *testing.T) {
	fixtures := loadSupportedTaggerFixtures(t)
	fixtures = append(fixtures, supportedTaggerFixture{
		language: "css",
		source:   "#main { color: red; }\n.item { display: block; }\n",
	})

	cache := &taggerCache{}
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
		src := []byte(fixture.source)
		op := uuid.NewString()
		opCtx := workcount.Operation(t.Context(), op)
		parsed := cache.tagWithOptions(opCtx, *entry, src, DefinitionFacts, true)
		if parsed.failure != nil || parsed.noTagger || parsed.tree == nil {
			violations = append(violations, fmt.Sprintf("%s: cached tag failed: %+v", fixture.language, parsed))
			if parsed.tree != nil {
				parsed.tree.Release()
			}
			continue
		}
		if parses := tsparsetest.Total(op); parses != 1 {
			violations = append(violations, fmt.Sprintf("%s: cached tag ran %d parses, want 1", fixture.language, parses))
		}
		tg, err := gotreesitter.NewTagger(entry.Language(), q)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: NewTagger failed: %v", fixture.language, err))
			parsed.tree.Release()
			continue
		}
		want := tg.TagTree(parsed.tree)
		parsed.tree.Release()
		if len(want) == 0 {
			violations = append(violations, fmt.Sprintf("%s: reference tagger produced 0 tags (vacuous parity)", fixture.language))
			continue
		}
		if !reflect.DeepEqual(parsed.facts.Tags, want) {
			violations = append(violations, fmt.Sprintf("%s: cached tagger mismatch:\ngot:  %+v\nwant: %+v", fixture.language, parsed.facts.Tags, want))
		}
	}
	if checked == 0 {
		t.Fatal("discovered 0 supported languages with a tags query")
	}
	if len(violations) > 0 {
		t.Fatalf("cached tagger parity violations across %d languages:\n%s", checked, strings.Join(violations, "\n"))
	}
}

func TestTagsFromBytesWithGrammarConcurrentAndRetainsTree(t *testing.T) {
	fixtures := []struct{ file, language, source, wantName string }{
		{"a.go", "go", "package p\nfunc AlphaRun() {}\n", "AlphaRun"},
		{"b.py", "python", "def beta_run():\n    return 1\n", "beta_run"},
		{"c.ts", "typescript", "export function gammaRun() { return 1; }\n", "gammaRun"},
	}
	var wg sync.WaitGroup
	for range 8 {
		for _, fixture := range fixtures {
			wg.Add(1)
			go func() {
				defer wg.Done()
				parsesOp := uuid.NewString()
				ctx := workcount.Operation(t.Context(), parsesOp)
				entry := grammars.DetectLanguageByName(fixture.language)
				outcome, tree := TagsFromBytesWithGrammar(ctx, fixture.file, []byte(fixture.source), entry, NavigationFacts)
				if tree == nil {
					t.Errorf("expected retained tree for %s", fixture.language)
					return
				}
				defer tree.Release()
				if tsparsetest.Total(parsesOp) != 1 || tsparsetest.Parses(parsesOp, entry.Language()) != 1 {
					t.Errorf("%s parses = %d, want 1 of its grammar", fixture.language, tsparsetest.Total(parsesOp))
				}
				if outcome.Failure != nil || outcome.Language != fixture.language || len(outcome.Tags) == 0 {
					t.Errorf("concurrent %s TagsFromBytesWithGrammar: %+v", fixture.language, outcome)
				}
				if outcome.Tags[0].Name != fixture.wantName {
					t.Errorf("concurrent %s tag name = %q, want %q", fixture.language, outcome.Tags[0].Name, fixture.wantName)
				}
				// Verify retained tree remains intact after subsequent calls on the same language.
				if string(tree.Source()) != fixture.source || tree.RootNode() == nil {
					t.Errorf("retained tree corrupted for %s", fixture.language)
				}
			}()
		}
	}
	wg.Wait()
}
