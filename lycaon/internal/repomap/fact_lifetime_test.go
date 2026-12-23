package repomap

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestConcurrentOwnerAccounting(t *testing.T) {
	cache := &taggerCache{}
	entry := *grammars.DetectLanguageByName("go")
	src := []byte("package p\nfunc live() { next() }\n")
	// Start all consumers cold on one query cache. Two independent owners
	// may proceed concurrently but never share a mutable parser result.
	var wg sync.WaitGroup
	for _, scope := range []FactScope{DefinitionFacts, NavigationFacts} {
		for _, keep := range []bool{true, false} {
			wg.Go(func() {
				p := cache.tagWithOptions(t.Context(), entry, src, scope, keep)
				if p.tree != nil {
					defer p.tree.Release()
				}
				if p.failure != nil || !p.facts.HasTagger || len(p.facts.Definitions) == 0 || (p.tree != nil) != keep {
					t.Errorf("scope %d transfer %t: %+v", scope, keep, p)
				}
				if (len(p.facts.Calls) > 0) != (scope == NavigationFacts) {
					t.Errorf("wrong call projection in scope %d: %+v", scope, p.facts)
				}
			})
		}
	}
	wg.Wait()
	if a, b, c := cache.compiled.Load(), cache.released.Load(), cache.transferred.Load(); a != 1 || b != 2 || c != 2 {
		t.Fatalf("compile/release/transfer=%d/%d/%d", a, b, c)
	}
}

func TestEmbeddedWorkAndCancellation(t *testing.T) {
	cache := &taggerCache{}
	entry := *grammars.DetectLanguageByName("html")
	src := []byte(strings.Repeat("<script>run()</script>\n", maxEmbeddedElements+1))
	calls := 0
	ctx := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { calls++ })
	d := cache.tag(ctx, entry, src)
	if d.failure != nil || calls != 1 || !d.facts.HasTagger {
		t.Fatalf("declarations ran %d parses: %+v", calls, d.failure)
	}
	p := cache.tagWithOptions(ctx, entry, src, NavigationFacts, true)
	if p.failure == nil || !p.failure.Incomplete() || p.tree != nil || !reflect.DeepEqual(p.facts, TreeFacts{}) || calls != 2+maxEmbeddedElements {
		t.Fatalf("unbounded or silent embedded gap: %d parses, %+v", calls, p.failure)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelCtx = tsparse.WithParseObserver(cancelCtx, func(lang *gotreesitter.Language, _ []byte) {
		if lang != entry.Language() {
			cancel()
		}
	})
	p = cache.tagWithOptions(cancelCtx, entry, src, NavigationFacts, true)
	if p.failure == nil || !errors.Is(p.failure, context.Canceled) || p.tree != nil || !reflect.DeepEqual(p.facts, TreeFacts{}) || calls != 4+maxEmbeddedElements {
		t.Fatalf("canceled navigation leaked facts or kept parsing: %d parses, %+v", calls, p.failure)
	}
	if cache.released.Load() != 3 || cache.transferred.Load() != 0 {
		t.Fatalf("unbalanced ownership: %d released, %d transferred", cache.released.Load(), cache.transferred.Load())
	}
}

func TestMissingQueryIsNotZeroMatches(t *testing.T) {
	lang := &gotreesitter.Language{}
	empty := gotreesitter.NewTree(&gotreesitter.Node{}, nil, lang)
	defer empty.Release()
	noQuery := grammars.LangEntry{Name: "empty-fact-grammar", Language: func() *gotreesitter.Language { return lang }}
	absent, err := AnalyzeTree(t.Context(), noQuery, empty, DefinitionFacts)
	testutil.FailErr(t, "unsupported query", err)
	if !reflect.DeepEqual(absent, TreeFacts{}) {
		t.Fatalf("unexpected query facts: %+v", absent)
	}
	entry := *grammars.DetectLanguageByName("python")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), []byte("# comment\n"), tsparse.Analysis)
	testutil.FailErr(t, "parse zero-match source", err)
	defer tree.Release()
	got, err := AnalyzeTree(t.Context(), entry, tree, DefinitionFacts)
	testutil.FailErr(t, "query zero-match tree", err)
	if !got.HasTagger || len(got.Tags) != 0 || len(got.Definitions) != 0 {
		t.Fatalf("missing query conflated with zero matches: %+v", got)
	}
}
