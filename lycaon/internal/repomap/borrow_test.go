package repomap

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func blockedScope(t *testing.T) (context.Context, chan struct{}, *atomic.Int32) {
	release := make(chan struct{})
	var calls atomic.Int32
	ctx := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) {
		calls.Add(1)
		<-release
	})
	return WithAnalysisScope(ctx, "generation"), release, &calls
}

func requireDrained(t *testing.T, ctx context.Context, released int) {
	t.Helper()
	g := ctx.Value(analysisKey{}).(*analysisScope)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 || g.bytes != 0 || len(g.pending) != 0 || g.releases != released {
		t.Fatalf("active=%d bytes=%d pending=%d releases=%d want %d", g.active, g.bytes, len(g.pending), g.releases, released)
	}
}

func TestMixedBorrowersShareWithoutDowngrading(t *testing.T) {
	for _, first := range []FactScope{DefinitionFacts, NavigationFacts} {
		synctest.Test(t, func(t *testing.T) {
			ctx, release, calls := blockedScope(t)
			e := *grammars.DetectLanguageByName("go")
			src := []byte("package p\nfunc Run() { next() }\n")
			cold := TagsFromBytes(t.Context(), "sample.go", src)
			if len(cold.Calls) != 1 || len(cold.Units) == 0 || len(cold.Callables) == 0 {
				t.Fatalf("incomplete control: %+v", cold)
			}
			var out FileTagOutcome
			var defs []DefinitionSpan
			var spansErr, visitErr error
			var borrowed TreeFacts
			tag := func() { out = TagsFromBytes(ctx, "sample.go", src) }
			decl := func() { defs, _, _, spansErr = DefinitionSpans(ctx, "go", "sample.go", src) }
			if first == DefinitionFacts {
				go decl()
				synctest.Wait()
				go tag()
			} else {
				go tag()
				synctest.Wait()
				go decl()
			}
			go func() {
				visitErr = BorrowFacts(ctx, e, src, DefinitionFacts, func(tree *gotreesitter.Tree, f TreeFacts) error {
					if tree.RootNode() == nil || len(f.Calls)+len(f.Units)+len(f.Callables) > 0 {
						return errors.New("unexpected scope")
					}
					borrowed = f
					f.Definitions[0].Name = "private"
					return nil
				})
			}()
			synctest.Wait()
			close(release)
			synctest.Wait()
			testutil.FailErr(t, "visit declaration tree", visitErr)
			testutil.FailErr(t, "project spans", spansErr)
			if calls.Load() != 1 || !reflect.DeepEqual(cold, out) || !reflect.DeepEqual(cold.Definitions, defs) || borrowed.Definitions[0].Name != "private" {
				t.Fatalf("lost projection or repeated host parse (%d): %+v, %+v", calls.Load(), defs, out)
			}
			requireDrained(t, ctx, 1)
		})
	}
}

func TestCanceledBorrowerLeavesPeerAndAuthorityIsolated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		peer := WithAnalysisScope(ctx, "generation")
		src := []byte("package p\nfunc Run() {}\n")
		owner, cancel := context.WithCancel(ctx)
		var left, kept, isolated FileTagOutcome
		go func() { left = TagsFromBytes(owner, "owner.go", src) }()
		synctest.Wait()
		go func() { kept = TagsFromBytes(ctx, "kept.go", src) }()
		go func() { isolated = TagsFromBytes(peer, "peer.go", src) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if left.Failure == nil || !errors.Is(left.Failure, context.Canceled) || len(left.Tags) > 0 {
			t.Fatalf("canceled owner not detached: %+v", left)
		}
		close(release)
		synctest.Wait()
		if calls.Load() != 2 || len(kept.Tags) != 1 || len(isolated.Tags) != 1 || kept.Tags[0].File != "kept.go" || isolated.Tags[0].File != "peer.go" {
			t.Fatalf("scope collision or repeated work (%d): %+v %+v", calls.Load(), kept, isolated)
		}
		requireDrained(t, ctx, 1)
		requireDrained(t, peer, 1)
	})
}

func TestFailedNavigationStillYieldsDefinitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		src := []byte("<h1>Title</h1>" + strings.Repeat("<script>run()</script>\n", maxEmbeddedElements+1))
		var out FileTagOutcome
		var decl []DefinitionSpan
		var err error
		go func() { out = TagsFromBytes(ctx, "example.html", src) }()
		synctest.Wait()
		go func() { decl, _, _, err = DefinitionSpans(ctx, "html", "", src) }()
		synctest.Wait()
		close(release)
		synctest.Wait()
		testutil.FailErr(t, "read definitions despite exhausted navigation", err)
		if calls.Load() != 1+maxEmbeddedElements || out.Skip.ParseIncomplete != 1 || len(out.Units) > 0 || len(decl) == 0 {
			t.Fatalf("hidden gap, extra parse or lost declarations (%d): %+v %+v", calls.Load(), out, decl)
		}
		requireDrained(t, ctx, maxEmbeddedElements+1)
	})
}

func TestScopeRejectsOvercommitAndSupportsReentry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		for i := range maxAnalysisFiles {
			src := []byte("package p\nfunc " + string(rune('a'+i)) + "(){}\n")
			go func() {
				if tags := TagsFromBytes(ctx, "sample.go", src); len(tags.Tags) != 1 {
					t.Errorf("admitted parse failed: %+v", tags)
				}
			}()
		}
		synctest.Wait()
		if out := TagsFromBytes(ctx, "sample.go", []byte("package full")); out.Skip.ParseIncomplete != 1 {
			t.Fatalf("overcommit yielded %+v", out)
		}
		close(release)
		synctest.Wait()
		requireDrained(t, ctx, maxAnalysisFiles)
		e := *grammars.DetectLanguageByName("go")
		body := []byte("package p\nfunc Private(){}\n")
		err := BorrowFacts(ctx, e, body, DefinitionFacts, func(_ *gotreesitter.Tree, _ TreeFacts) error {
			_, _, _, err := DefinitionSpans(ctx, "go", "", body)
			return err
		})
		testutil.FailErr(t, "reentrant visit", err)
		if calls.Load() != maxAnalysisFiles+2 {
			t.Fatalf("unexpected parse count %d", calls.Load())
		}
		requireDrained(t, ctx, maxAnalysisFiles+2)
	})
}
