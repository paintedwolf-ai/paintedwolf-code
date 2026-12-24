package repomap

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// borrowedTags reads navigation facts as a borrower, the non-retaining path
// scoped readers share, and projects them as file tags.
func borrowedTags(ctx context.Context, rel string, src []byte) (FileTagOutcome, error) {
	entry := detectGrammar(ctx, filepath.Base(rel), src, filekind.DepthDeep)
	var out FileTagOutcome
	err := BorrowFacts(ctx, *entry, src, NavigationFacts, func(_ *gotreesitter.Tree, f TreeFacts) error {
		out = f.FileTags(rel, entry.Name, src)
		return nil
	})
	return out, err
}

func TestRegionLimitLeavesTheRestOfTheFile(t *testing.T) {
	operation := t.Name()
	ctx := workcount.Operation(t.Context(), operation)
	src := []byte("<h1>Title</h1>" + strings.Repeat("<script>run()</script>\n", MaxEmbeddedRegions+1))
	out, err := borrowedTags(ctx, "example.html", src)
	testutil.FailErr(t, "read navigation", err)
	if parses := tsparsetest.Total(operation); parses != 1+MaxEmbeddedRegions {
		t.Fatalf("%d parses, want the page and %d scripts", parses, MaxEmbeddedRegions)
	}
	decl, _, _, err := DefinitionSpans(ctx, "html", "", src)
	testutil.FailErr(t, "read definitions", err)
	if len(out.Gaps) != 1 || out.Gaps[0].Reason != EmbedLimit || len(out.Calls) != MaxEmbeddedRegions || len(decl) == 0 || !slices.Equal(out.Definitions, decl) {
		t.Fatalf("hidden gap or lost declarations: %+v %+v", out, decl)
	}
}

func TestVisitorPanicIsAFailure(t *testing.T) {
	entry := *grammars.DetectLanguageByName("go")
	err := BorrowFacts(t.Context(), entry, []byte("package p"), DefinitionFacts, func(*gotreesitter.Tree, TreeFacts) error { panic("projection failed") })
	var failure *tsparse.Failure
	if !errors.As(err, &failure) || failure.Reason != "panic" {
		t.Fatalf("visitor panic = %v", err)
	}
}

// navigationTags tags src through TagsFromBytesWithGrammar after the same
// grammar detection the file outline uses, releasing any retained tree.
func navigationTags(ctx context.Context, rel string, src []byte) FileTagOutcome {
	out, tree := TagsFromBytesWithGrammar(ctx, rel, src, detectGrammar(ctx, filepath.Base(strings.TrimSpace(rel)), src, filekind.DepthDeep), NavigationFacts)
	if tree != nil {
		tree.Release()
	}
	return out
}
