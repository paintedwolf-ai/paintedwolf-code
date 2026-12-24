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

func requireDrained(t *testing.T, ctx context.Context) {
	t.Helper()
	g := ctx.Value(analysisKey{}).(*analysisScope)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 || len(g.pending) != 0 {
		t.Fatalf("active=%d pending=%d", g.active, len(g.pending))
	}
}

// borrowedTags reads file tags as a borrower, the path scoped readers share.
func borrowedTags(ctx context.Context, rel string, src []byte) (FileTagOutcome, error) {
	entry := detectGrammar(ctx, filepath.Base(rel), src, filekind.DepthDeep)
	var out FileTagOutcome
	err := BorrowFacts(ctx, *entry, src, func(_ *gotreesitter.Tree, f TreeFacts) error {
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

func TestScopedReadersShareOneParse(t *testing.T) {
	for _, spansFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, release, calls := blockedScope(t)
			e := *grammars.DetectLanguageByName("go")
			src := []byte("package p\nfunc Run() { next() }\n")
			cold, err := borrowedTags(t.Context(), "sample.go", src)
			testutil.FailErr(t, "unshared tags", err)
			if len(cold.Definitions) != 1 {
				t.Fatalf("incomplete control: %+v", cold)
			}
			var out FileTagOutcome
			var defs []DefinitionSpan
			var spansErr, visitErr, tagErr error
			var borrowed TreeFacts
			readers := []func(){
				func() { defs, _, _, spansErr = DefinitionSpans(ctx, "go", "sample.go", src) },
				func() { out, tagErr = borrowedTags(ctx, "sample.go", src) },
			}
			if !spansFirst {
				slices.Reverse(readers)
			}
			for _, read := range readers {
				go read()
				synctest.Wait()
			}
			go func() {
				visitErr = BorrowFacts(ctx, e, src, func(tree *gotreesitter.Tree, f TreeFacts) error {
					if tree.RootNode() == nil {
						return errors.New("released tree")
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
			testutil.FailErr(t, "borrow tags", tagErr)
			testutil.FailErr(t, "project spans", spansErr)
			if calls.Load() != 1 || !reflect.DeepEqual(cold, out) || !reflect.DeepEqual(cold.Definitions, defs) || borrowed.Definitions[0].Name != "private" {
				t.Fatalf("lost projection or repeated parse (%d): %+v, %+v", calls.Load(), defs, out)
			}
			requireDrained(t, ctx)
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
		requireDrained(t, ctx)
		requireDrained(t, peer)
	})
}

func TestScopeRejectsOvercommitAndSupportsReentry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, calls := blockedScope(t)
		for i := range tsparse.MaxAnalysisFiles {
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
		requireDrained(t, ctx)
		e := *grammars.DetectLanguageByName("go")
		body := []byte("package p\nfunc Private(){}\n")
		err := BorrowFacts(ctx, e, body, func(_ *gotreesitter.Tree, _ TreeFacts) error {
			_, _, _, err := DefinitionSpans(ctx, "go", "", body)
			return err
		})
		testutil.FailErr(t, "reentrant visit", err)
		if calls.Load() != tsparse.MaxAnalysisFiles+2 {
			t.Fatalf("unexpected parse count %d", calls.Load())
		}
		requireDrained(t, ctx)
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
				results[i] = BorrowFacts(ctx, e, []byte("package p"), func(*gotreesitter.Tree, TreeFacts) error { return errors.New("unexpected visitor") })
			}()
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		var a, b *tsparse.Failure
		if parses.Load() != 1 || !errors.As(results[0], &a) || !errors.As(results[1], &b) || a == b || a.Reason != "panic" || b.Reason != a.Reason {
			t.Fatalf("shared mutable parse failure or unexpected result: %v", results)
		}
		requireDrained(t, ctx)
	})
}

func TestBorrowPanicAndSizeLimitRelease(t *testing.T) {
	ctx := WithAnalysisScope(t.Context(), "v1")
	entry := *grammars.DetectLanguageByName("go")
	for i, body := range [][]byte{make([]byte, tsparse.MaxAnalysisBytes+1), []byte("package p")} {
		err := BorrowFacts(ctx, entry, body, func(*gotreesitter.Tree, TreeFacts) error { panic("projection failed") })
		var failure *tsparse.Failure
		if !errors.As(err, &failure) || i == 0 && !failure.Incomplete() || i == 1 && failure.Reason != "panic" {
			t.Fatalf("borrow failure %d: %v", i, err)
		}
		requireDrained(t, ctx)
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
	requireDrained(t, owner)
}

// sourceTags tags src through TagsFromBytesWithGrammar after the same
// grammar detection the file outline uses, releasing any retained tree.
func sourceTags(ctx context.Context, rel string, src []byte) FileTagOutcome {
	out, tree := TagsFromBytesWithGrammar(ctx, rel, src, detectGrammar(ctx, filepath.Base(strings.TrimSpace(rel)), src, filekind.DepthDeep))
	if tree != nil {
		tree.Release()
	}
	return out
}
