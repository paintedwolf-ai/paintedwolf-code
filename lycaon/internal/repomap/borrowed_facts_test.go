package repomap_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// The A4 inventory already asserts exact source witnesses for all supported
// languages plus TSX. Compare each independent acquisition with both orders of
// borrowing the same live tree. The parser observer is below every consumer.
func TestBorrowedTreeParity(t *testing.T) {
	for _, fx := range a4LanguageFixtures {
		t.Run(fx.lang, func(t *testing.T) {
			entry := filekind.Detect(t.Context(), filekind.DetectReq{Filename: fx.filename, HeadSample: []byte(fx.src), Mode: filekind.DepthDeep}).Grammar
			if entry == nil || entry.Name != fx.lang {
				t.Fatalf("unexpected routing for %s: %v", fx.filename, entry)
			}
			want := repomap.NavigationTags(t.Context(), fx.filename, []byte(fx.src))
			if want.Failure != nil || len(want.Units) == 0 {
				t.Fatalf("missing independent navigation evidence: %+v", want)
			}
			for _, first := range []repomap.FactScope{repomap.DefinitionFacts, repomap.NavigationFacts} {
				borrowAndCompare(t, fx, *entry, want, first)
			}
		})
	}
}

func borrowAndCompare(t *testing.T, fx a4LanguageFixture, entry grammars.LangEntry, want repomap.FileTagOutcome, first repomap.FactScope) {
	t.Helper()
	src := []byte(fx.src)
	hosts, embedded := 0, 0
	ctx := tsparse.WithParseObserver(t.Context(), func(lang *gotreesitter.Language, body []byte) {
		if lang == entry.Language() && bytes.Equal(body, src) {
			hosts++
		} else {
			embedded++
			if len(body) == 0 || len(body) >= len(src) || !bytes.Contains(src, body) {
				t.Errorf("unmapped region of %d bytes", len(body))
			}
		}
	})
	owned, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
	testutil.FailErr(t, "parse independent host", err)
	nav, decl := func() (repomap.TreeFacts, repomap.TreeFacts) {
		defer owned.Release()
		tagger, err := gotreesitter.NewTagger(entry.Language(), grammars.ResolveTagsQuery(entry))
		testutil.FailErr(t, "compile independent query", err)
		raw := tagger.TagTree(owned)
		scopes := []repomap.FactScope{repomap.DefinitionFacts, repomap.NavigationFacts}
		if first == repomap.NavigationFacts {
			slices.Reverse(scopes)
		}
		var nav, decl repomap.TreeFacts
		for _, scope := range scopes {
			before := embedded
			f, err := repomap.AnalyzeTree(ctx, entry, owned, scope)
			testutil.FailErr(t, "borrow host", err)
			if !f.HasTagger || !reflect.DeepEqual(f.Tags, raw) {
				t.Fatalf("tag disagreement in scope %d: %+v", scope, f)
			}
			if owned.RootNode() == nil || !bytes.Equal(owned.Source(), src) {
				t.Fatal("borrow changed owner tree")
			}
			if scope == repomap.DefinitionFacts {
				decl = f
				if before != embedded || len(f.Units)+len(f.Calls)+len(f.Callables) != 0 {
					t.Fatalf("declaration-only performed navigation work: %+v", f)
				}
			} else {
				nav = f
			}
		}
		return nav, decl
	}()
	expected := 0
	if fx.lang == "html" || fx.lang == "vue" {
		expected = 1
	}
	if hosts != 1 || embedded != expected {
		t.Fatalf("parsers host=%d embedded=%d want 1 and %d", hosts, embedded, expected)
	}
	all := nav.FileTags(fx.filename, entry.Name, src).Definitions
	// Both projections must remain independent after release and source reuse.
	clear(src)
	if !reflect.DeepEqual(nav.Units, want.Units) || !reflect.DeepEqual(nav.Calls, want.Calls) || !reflect.DeepEqual(nav.Callables, want.Callables) || !reflect.DeepEqual(decl.Definitions, nav.Definitions) || !reflect.DeepEqual(all, want.Definitions) {
		t.Fatalf("detached projections changed: %+v / %+v", nav, decl)
	}
}

func TestBorrowBoundaryFailures(t *testing.T) {
	entry := *filekind.GrammarForPath("sample.go")
	src := []byte("package p\nfunc broken( {\n")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
	testutil.FailErr(t, "parse recovered tree", err)
	defer tree.Release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f, err := repomap.AnalyzeTree(ctx, entry, tree, repomap.NavigationFacts)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(f, repomap.TreeFacts{}) {
		t.Fatalf("canceled borrow: %+v, %v", f, err)
	}
	for _, wrong := range []grammars.LangEntry{*filekind.GrammarForPath("sample.py"), {Name: "panic", Language: func() *gotreesitter.Language { panic("invalid grammar") }}} {
		f, err = repomap.AnalyzeTree(t.Context(), wrong, tree, repomap.NavigationFacts)
		if err == nil || !reflect.DeepEqual(f, repomap.TreeFacts{}) {
			t.Fatalf("invalid grammar: %+v, %v", f, err)
		}
	}
	f, err = repomap.AnalyzeTree(t.Context(), entry, tree, repomap.DefinitionFacts)
	testutil.FailErr(t, "read original after failed borrowers", err)
	if !f.HasTagger || !tree.RootNode().HasErrorOrMissing() || !bytes.Equal(tree.Source(), src) {
		t.Fatalf("lost source ownership or recovery evidence: %+v", f)
	}
}
