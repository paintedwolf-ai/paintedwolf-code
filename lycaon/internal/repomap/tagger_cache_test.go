package repomap

import (
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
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
			parsed := cache.tag(t.Context(), entry, src)
			if parsed.failure != nil || parsed.noTagger {
				t.Fatalf("cached tag %s: %+v", fixture.language, parsed)
			}
			tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
			testutil.FailErr(t, "parse", err)
			defer tree.Release()

			q := grammars.ResolveTagsQuery(entry)
			tg, err := gotreesitter.NewTagger(entry.Language(), q)
			if err != nil {
				t.Fatalf("NewTagger %s: %v", fixture.language, err)
			}
			want := tg.TagTree(tree)
			if !reflect.DeepEqual(parsed.facts.Tags, want) {
				t.Fatalf("tag parity mismatch for %s:\ngot:  %+v\nwant: %+v", fixture.language, parsed.facts.Tags, want)
			}
		})
	}
}
