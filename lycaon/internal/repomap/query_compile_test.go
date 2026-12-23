package repomap

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/odvcencio/gotreesitter/grammars"
)

// One query cache serves every registered grammar. Each distinct tags query
// compiles exactly once, whether declarations or navigation (calls, units
// and callables) asks first, alone or concurrently, with or without a
// transferred tree. A grammar without a tags query compiles nothing.
func TestEveryRegisteredGrammarCompilesOnce(t *testing.T) {
	cache := &taggerCache{}
	want := map[taggerKey]bool{}
	var entries []grammars.LangEntry
	var unloadable []string
	for _, entry := range grammars.AllLanguages() {
		lang := entry.Language()
		if lang == nil {
			unloadable = append(unloadable, entry.Name)
			continue
		}
		entries = append(entries, entry)
		if entry.Name != "markdown" && strings.TrimSpace(grammars.ResolveTagsQuery(entry)) != "" {
			want[taggerKey{entry.Name, entry.TagsQuery, lang}] = true
		}
	}
	for _, name := range filekind.SupportedLanguages() {
		if !slices.ContainsFunc(entries, func(e grammars.LangEntry) bool { return e.Name == name }) {
			t.Fatalf("supported grammar %s is not loadable from the registry", name)
		}
	}
	scopes := []FactScope{DefinitionFacts, NavigationFacts}
	for i, entry := range entries {
		if p := cache.tagWithOptions(t.Context(), entry, nil, scopes[i%2], false); p.tree != nil {
			t.Fatalf("%s transferred an untaken tree", entry.Name)
		}
	}
	if got := cache.compiled.Load(); got != uint64(len(want)) || len(want) == 0 {
		t.Fatalf("cold compilations %d, want %d distinct queries over %d grammars", got, len(want), len(entries))
	}
	var wg sync.WaitGroup
	for _, entry := range entries {
		for _, scope := range scopes {
			for _, keep := range []bool{false, true} {
				wg.Go(func() {
					if p := cache.tagWithOptions(t.Context(), entry, nil, scope, keep); p.tree != nil {
						p.tree.Release()
					}
				})
			}
		}
	}
	wg.Wait()
	if got := cache.compiled.Load(); got != uint64(len(want)) {
		t.Fatalf("warm requests compiled %d more queries", got-uint64(len(want)))
	}
	t.Logf("%d grammars, %d distinct queries, %d unloadable %v", len(entries), len(want), len(unloadable), unloadable)
}
