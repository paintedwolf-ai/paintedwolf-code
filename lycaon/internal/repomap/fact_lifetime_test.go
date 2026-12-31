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

// Readers that start together each get the facts of their own text, and a tree
// that no other reader releases.
func TestConcurrentReadersOwnTheirTrees(t *testing.T) {
	texts := map[string]string{
		"go":         "package p\nfunc Alpha() {}\n",
		"python":     "def Alpha():\n    return 1\n",
		"typescript": "export function Alpha() { return 1; }\n",
	}
	var wg sync.WaitGroup
	for range 8 {
		for language, text := range texts {
			wg.Go(func() {
				err := BorrowFacts(t.Context(), *grammars.DetectLanguageByName(language), []byte(text), func(tree *gotreesitter.Tree, facts TreeFacts) error {
					if tree.RootNode() == nil || string(tree.Source()) != text || len(facts.Definitions) != 1 || facts.Definitions[0].Name != "Alpha" {
						t.Errorf("%s: %+v", language, facts)
					}
					return nil
				})
				if err != nil {
					t.Errorf("%s: %v", language, err)
				}
			})
		}
	}
	wg.Wait()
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
