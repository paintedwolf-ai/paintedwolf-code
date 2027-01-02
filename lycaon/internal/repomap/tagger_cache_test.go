package repomap

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/google/uuid"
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

func TestCachedQueryMatchesGotreesitterTaggerParity(t *testing.T) {
	fixtures := []struct{ language, source string }{
		{"go", "package p\ntype Box struct{}\nfunc (b *Box) Run() {}\n"},
		{"python", "class Box:\n    def run(self):\n        return 1\n"},
		{"typescript", "export interface Box { run(): void }\nexport function make() {}\n"},
		{"rust", "pub struct Box {}\npub fn run() {}\n"},
		{"css", "#main { color: red; }\n.item { display: block; }\n"},
		{"html", "<!DOCTYPE html><html><body><h1>Title</h1></body></html>\n"},
	}
	cache := &taggerCache{}
	for _, fixture := range fixtures {
		t.Run(fixture.language, func(t *testing.T) {
			entry := *grammars.DetectLanguageByName(fixture.language)
			src := []byte(fixture.source)
			parsed := cache.tagWithOptions(t.Context(), entry, src, true)
			if parsed.failure != nil || parsed.noTagger || parsed.tree == nil {
				t.Fatalf("cached tag %s: %+v", fixture.language, parsed)
			}
			defer parsed.tree.Release()

			q := grammars.ResolveTagsQuery(entry)
			tg, err := gotreesitter.NewTagger(entry.Language(), q)
			if err != nil {
				t.Fatalf("NewTagger %s: %v", fixture.language, err)
			}
			want := tg.TagTree(parsed.tree)
			if !reflect.DeepEqual(parsed.facts.Tags, want) {
				t.Fatalf("tag parity mismatch for %s:\ngot:  %+v\nwant: %+v", fixture.language, parsed.facts.Tags, want)
			}
		})
	}
}

func TestTagsFromBytesWithGrammarConcurrentAndRetainsTree(t *testing.T) {
	fixtures := []struct{ file, language, sourceFmt, wantFmt string }{
		{"a.go", "go", "package p\nfunc AlphaRun%d() {}\n", "AlphaRun%d"},
		{"b.py", "python", "def beta_run_%d():\n    return 1\n", "beta_run_%d"},
		{"c.ts", "typescript", "export function gammaRun%d() { return 1; }\n", "gammaRun%d"},
	}
	var wg sync.WaitGroup
	for iter := range 8 {
		for _, fixture := range fixtures {
			wg.Add(1)
			go func(iter int) {
				defer wg.Done()
				source := fmt.Sprintf(fixture.sourceFmt, iter)
				wantName := fmt.Sprintf(fixture.wantFmt, iter)
				parsesOp := uuid.NewString()
				ctx := workcount.Operation(t.Context(), parsesOp)
				entry := grammars.DetectLanguageByName(fixture.language)
				outcome, tree := TagsFromBytesWithGrammar(ctx, fixture.file, []byte(source), entry)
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
					return
				}
				if outcome.Tags[0].Name != wantName {
					t.Errorf("concurrent %s iter %d tag name = %q, want %q", fixture.language, iter, outcome.Tags[0].Name, wantName)
				}
				// Verify retained tree remains intact after subsequent calls on the same language.
				if string(tree.Source()) != source || tree.RootNode() == nil {
					t.Errorf("retained tree corrupted for %s iter %d", fixture.language, iter)
				}
			}(iter)
		}
	}
	wg.Wait()
}
