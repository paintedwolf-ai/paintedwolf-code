package repomap

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/filekind"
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

// incompleteFailure reports a typed parse stop that leaves the reader's
// facts incomplete, the stop a tag reader records as ParseIncomplete.
func incompleteFailure(err error) bool {
	var failure *tsparse.Failure
	return errors.As(err, &failure) && failure.Incomplete()
}

func TestMixedBorrowersShareWithoutDowngrading(t *testing.T) {
	for _, first := range []FactScope{DefinitionFacts, NavigationFacts} {
		synctest.Test(t, func(t *testing.T) {
			ctx, release, calls := blockedScope(t)
			e := *grammars.DetectLanguageByName("go")
			src := []byte("package p\nfunc Run() { next() }\n")
			cold, err := borrowedTags(t.Context(), "sample.go", src)
			testutil.FailErr(t, "cold navigation", err)
			if len(cold.Calls) != 1 || len(cold.Units) == 0 || len(cold.Callables) == 0 {
				t.Fatalf("incomplete control: %+v", cold)
			}
			var out FileTagOutcome
			var defs []DefinitionSpan
			var spansErr, visitErr, tagErr error
			var borrowed TreeFacts
			tag := func() { out, tagErr = borrowedTags(ctx, "sample.go", src) }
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
			testutil.FailErr(t, "borrow navigation", tagErr)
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
		owner, cancel := context.WithCancel(tsparse.WithParseObserver(ctx, func(*gotreesitter.Language, []byte) { panic("used waiter-specific observer") }))
		var left, kept, isolated FileTagOutcome
		var leftErr, keptErr, isolatedErr error
		go func() { left, leftErr = borrowedTags(owner, "owner.go", src) }()
		synctest.Wait()
		sibling, err := AttachAnalysisScope(t.Context(), ctx, "generation")
		testutil.FailErr(t, "attach peer context", err)
		go func() { kept, keptErr = borrowedTags(sibling, "kept.go", src) }()
		go func() { isolated, isolatedErr = borrowedTags(peer, "peer.go", src) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if !errors.Is(leftErr, context.Canceled) || len(left.Tags) > 0 {
			t.Fatalf("canceled owner not detached: %v %+v", leftErr, left)
		}
		close(release)
		synctest.Wait()
		testutil.FailErr(t, "attached peer", keptErr)
		testutil.FailErr(t, "isolated peer", isolatedErr)
		if calls.Load() != 2 || len(kept.Tags) != 1 || len(isolated.Tags) != 1 || kept.Tags[0].File != "kept.go" || isolated.Tags[0].File != "peer.go" {
			t.Fatalf("scope collision or repeated work (%d): %+v %+v", calls.Load(), kept, isolated)
		}
		requireDrained(t, ctx, 1)
		requireDrained(t, peer, 1)
	})
}

func TestRegionLimitLeavesTheRestOfTheFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		src := []byte("<h1>Title</h1>" + strings.Repeat("<script>run()</script>\n", MaxEmbeddedRegions+1))
		var out FileTagOutcome
		var decl []DefinitionSpan
		var err, navErr error
		go func() { out, navErr = borrowedTags(ctx, "example.html", src) }()
		synctest.Wait()
		go func() { decl, _, _, err = DefinitionSpans(ctx, "html", "", src) }()
		synctest.Wait()
		close(release)
		synctest.Wait()
		testutil.FailErr(t, "read definitions despite exhausted navigation", err)
		if calls.Load() != 1+MaxEmbeddedRegions || navErr != nil || len(out.Gaps) != 1 || out.Gaps[0].Reason != EmbedLimit || len(out.Calls) != MaxEmbeddedRegions || len(decl) == 0 || !slices.Equal(out.Definitions, decl) {
			t.Fatalf("hidden gap, extra parse or lost declarations (%d): %v %+v %+v", calls.Load(), navErr, out, decl)
		}
		requireDrained(t, ctx, MaxEmbeddedRegions+1)
	})
}

func TestScopeRejectsOvercommitAndSupportsReentry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		for i := range maxAnalysisFiles {
			src := []byte("package p\nfunc " + string(rune('a'+i)) + "(){}\n")
			go func() {
				if tags, err := borrowedTags(ctx, "sample.go", src); err != nil || len(tags.Tags) != 1 {
					t.Errorf("admitted parse failed: %v %+v", err, tags)
				}
			}()
		}
		synctest.Wait()
		if out, err := borrowedTags(ctx, "sample.go", []byte("package full")); !incompleteFailure(err) || len(out.Tags) > 0 {
			t.Fatalf("overcommit yielded %v %+v", err, out)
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

func TestParseFailureIsOwnedPerReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var parses atomic.Int32
		ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) {
			parses.Add(1)
			<-release
			panic("injected parser fault")
		}), "v1")
		e := *grammars.DetectLanguageByName("go")
		var results [2]error
		for i := range results {
			go func() {
				results[i] = BorrowFacts(ctx, e, []byte("package p"), DefinitionFacts, func(*gotreesitter.Tree, TreeFacts) error { return errors.New("unexpected visitor") })
			}()
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		var a, b *tsparse.Failure
		if parses.Load() != 1 || !errors.As(results[0], &a) || !errors.As(results[1], &b) || a == b || a.Reason != "panic" || b.Reason != a.Reason {
			t.Fatalf("shared mutable parse failure or unexpected result: %v", results)
		}
		requireDrained(t, ctx, 0)
	})
}

func TestEmbeddedFailureIsAGap(t *testing.T) {
	entry := *grammars.DetectLanguageByName("html")
	src := []byte("<h1>Title</h1><script>emit()</script>")
	var regions atomic.Int32
	ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(lang *gotreesitter.Language, _ []byte) {
		if lang != entry.Language() {
			regions.Add(1)
			panic("fault in nested grammar")
		}
	}), "v1")
	out, err := borrowedTags(ctx, "child.html", src)
	if err != nil || len(out.Gaps) != 1 || out.Gaps[0].Reason != EmbedUnfinished || len(out.Definitions) == 0 || regions.Load() != 1 {
		t.Fatalf("lost region failure: %v %+v, parses=%d", err, out, regions.Load())
	}
	requireDrained(t, ctx, 1)
}

func TestBorrowPanicAndSizeLimitRelease(t *testing.T) {
	ctx := WithAnalysisScope(t.Context(), "v1")
	entry := *grammars.DetectLanguageByName("go")
	for i, body := range [][]byte{make([]byte, tsparse.MaxSourceBytes+1), []byte("package p")} {
		err := BorrowFacts(ctx, entry, body, DefinitionFacts, func(*gotreesitter.Tree, TreeFacts) error { panic("projection failed") })
		var failure *tsparse.Failure
		if !errors.As(err, &failure) || i == 0 && !failure.Incomplete() || i == 1 && failure.Reason != "panic" {
			t.Fatalf("borrow failure %d: %v", i, err)
		}
		requireDrained(t, ctx, i)
	}
}

func TestAttachRequiresMatchingLiveScope(t *testing.T) {
	type reservation struct{}
	child, cancel := context.WithCancel(context.WithValue(t.Context(), reservation{}, 1))
	parent, revoke := context.WithCancel(t.Context())
	defer cancel()
	defer revoke()
	owner := WithAnalysisScope(parent, "root-a.revision")
	for _, token := range []string{"", "root-b.revision", "root-a.old"} {
		if _, err := AttachAnalysisScope(child, owner, token); err == nil {
			t.Fatalf("accepted different authority %q", token)
		}
	}
	attached, err := AttachAnalysisScope(child, owner, "root-a.revision")
	testutil.FailErr(t, "attach matching scope", err)
	if !WithinAnalysisScope(attached) || attached.Value(reservation{}) != 1 || WithinAnalysisScope(child) {
		t.Fatal("scope attachment changed origin or dropped caller state")
	}
	cancel()
	if _, err := borrowedTags(attached, "p.go", []byte("package p")); !errors.Is(err, context.Canceled) || owner.Err() != nil {
		t.Fatalf("child cancellation leaked: %v", err)
	}
	late, err := AttachAnalysisScope(t.Context(), owner, "root-a.revision")
	testutil.FailErr(t, "attach live caller", err)
	revoke()
	if _, err := borrowedTags(late, "p.go", []byte("package p")); !errors.Is(err, context.Canceled) {
		t.Fatalf("released authority still admitted work: %v", err)
	}
	if _, err = AttachAnalysisScope(t.Context(), owner, "root-a.revision"); !errors.Is(err, context.Canceled) {
		t.Fatalf("reattached to released authority: %v", err)
	}
	requireDrained(t, owner, 0)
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
