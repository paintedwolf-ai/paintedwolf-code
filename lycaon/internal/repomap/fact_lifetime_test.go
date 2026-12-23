package repomap

import (
	"bytes"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Readers that start cold on one query cache each own an independent tree.
func TestConcurrentReadersOwnTheirTrees(t *testing.T) {
	cache := &taggerCache{}
	entry := *grammars.DetectLanguageByName("go")
	src := []byte("package p\nfunc live() { next() }\n")
	keep := []bool{true, false, true, false}
	results := make([]tagParseResult, len(keep))
	var wg sync.WaitGroup
	for i := range keep {
		wg.Go(func() { results[i] = cache.tagWithOptions(t.Context(), entry, src, keep[i]) })
	}
	wg.Wait()
	for i, p := range results {
		if p.failure != nil || !p.facts.HasTagger || len(p.facts.Definitions) != 1 || (p.tree != nil) != keep[i] {
			t.Fatalf("reader %d keeping its tree %t: %+v", i, keep[i], p)
		}
		if p.tree == nil {
			continue
		}
		if p.tree.RootNode() == nil || !bytes.Equal(p.tree.Source(), src) {
			t.Fatalf("another reader released the tree of reader %d", i)
		}
		p.tree.Release()
	}
}

func TestMissingQueryIsNotZeroMatches(t *testing.T) {
	lang := &gotreesitter.Language{}
	empty := gotreesitter.NewTree(&gotreesitter.Node{}, nil, lang)
	defer empty.Release()
	noQuery := grammars.LangEntry{Name: "empty-fact-grammar", Language: func() *gotreesitter.Language { return lang }}
	absent, err := AnalyzeTree(t.Context(), noQuery, empty)
	testutil.FailErr(t, "unsupported query", err)
	if !reflect.DeepEqual(absent, TreeFacts{}) {
		t.Fatalf("unexpected query facts: %+v", absent)
	}
	entry := *grammars.DetectLanguageByName("python")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), []byte("# comment\n"), tsparse.Analysis)
	testutil.FailErr(t, "parse zero-match source", err)
	defer tree.Release()
	got, err := AnalyzeTree(t.Context(), entry, tree)
	testutil.FailErr(t, "query zero-match tree", err)
	if !got.HasTagger || len(got.Tags) != 0 || len(got.Definitions) != 0 {
		t.Fatalf("missing query conflated with zero matches: %+v", got)
	}
}
