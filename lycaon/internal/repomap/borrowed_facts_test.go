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
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Facts borrowed from a live tree match an independent acquisition in every
// language, need no further parse, and outlive the tree and its source.
func TestBorrowedTreeParity(t *testing.T) {
	for _, fx := range languageFixtures {
		t.Run(fx.lang, func(t *testing.T) {
			src := []byte(fx.src)
			detected := filekind.Detect(t.Context(), filekind.DetectReq{Filename: fx.filename, HeadSample: src, Mode: filekind.DepthDeep}).Grammar
			if detected == nil || detected.Name != fx.lang {
				t.Fatalf("unexpected routing for %s: %v", fx.filename, detected)
			}
			entry := *detected
			out, doc := repomap.DocumentTags(t.Context(), fx.filename, src, detected)
			if out.Failure != nil || len(out.Definitions) == 0 {
				t.Fatalf("missing independent definitions: %+v", out)
			}
			want := out.Definitions
			if doc != nil {
				// A tree says nothing of the scripts in its text.
				want = doc.Definitions
				doc.Release()
			}
			if page := bytes.Index(src, []byte("<script")); filekind.EmbedsScripts(fx.lang) && page >= 0 {
				// The tree of a page has no declarations of its scripts.
				script := page + bytes.IndexByte(src[page:], '>')
				want.Definitions = slices.DeleteFunc(want.Definitions, func(d repomap.DefinitionSpan) bool {
					return d.StartByte > script && d.EndByte <= bytes.LastIndex(src, []byte("</script"))
				})
			}
			var parses tsparsetest.Counter
			ctx := parses.Count(t.Context())
			owned, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
			testutil.FailErr(t, "parse independent host", err)
			facts := borrowTwice(t, ctx, entry, owned, want)
			if parses.Load() != 1 {
				t.Fatalf("borrowing parsed again: %d parses", parses.Load())
			}
			clear(src)
			if !slices.Equal(facts.Definitions, want) {
				t.Fatalf("detached definitions changed: %+v", facts.Definitions)
			}
		})
	}
}

// borrowTwice releases owned after checking that two borrowers read the same
// facts from it and leave it intact.
func borrowTwice(t *testing.T, ctx context.Context, entry grammars.LangEntry, owned *gotreesitter.Tree, want []repomap.DefinitionSpan) repomap.TreeFacts {
	t.Helper()
	defer owned.Release()
	src := bytes.Clone(owned.Source())
	tagger, err := gotreesitter.NewTagger(entry.Language(), grammars.ResolveTagsQuery(entry))
	testutil.FailErr(t, "compile independent query", err)
	raw := tagger.TagTree(owned)
	var facts repomap.TreeFacts
	for range 2 {
		facts, err = repomap.AnalyzeTree(ctx, entry, owned)
		testutil.FailErr(t, "borrow host", err)
		if !facts.HasTagger || !slices.Equal(facts.Tags, raw) || !slices.Equal(facts.Definitions, want) {
			t.Fatalf("tag or definition disagreement: %+v", facts)
		}
		if owned.RootNode() == nil || !bytes.Equal(owned.Source(), src) {
			t.Fatal("borrow changed caller tree")
		}
	}
	return facts
}

func TestBorrowBoundaryFailures(t *testing.T) {
	entry := *filekind.GrammarForPath("sample.go")
	src := []byte("package p\nfunc broken( {\n")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
	testutil.FailErr(t, "parse recovered tree", err)
	defer tree.Release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f, err := repomap.AnalyzeTree(ctx, entry, tree)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(f, repomap.TreeFacts{}) {
		t.Fatalf("canceled borrow: %+v, %v", f, err)
	}
	for _, wrong := range []grammars.LangEntry{*filekind.GrammarForPath("sample.py"), {Name: "panic", Language: func() *gotreesitter.Language { panic("invalid grammar") }}} {
		f, err = repomap.AnalyzeTree(t.Context(), wrong, tree)
		if err == nil || !reflect.DeepEqual(f, repomap.TreeFacts{}) {
			t.Fatalf("invalid grammar: %+v, %v", f, err)
		}
	}
	f, err = repomap.AnalyzeTree(t.Context(), entry, tree)
	testutil.FailErr(t, "read original after failed borrowers", err)
	if !f.HasTagger || !tree.RootNode().HasErrorOrMissing() || !bytes.Equal(tree.Source(), src) {
		t.Fatalf("lost source custody or recovery evidence: %+v", f)
	}
}
