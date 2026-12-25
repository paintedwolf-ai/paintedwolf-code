package symbolsearch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSymbolSearchUsesIndexedDeclarationsAndPreservesCapsAndRanking(t *testing.T) {
	// Build >60 files with >250 matching declarations to verify that:
	// 1. IndexedDeclarations serves ranked results matching live discovery.
	// 2. symbolsearch.MaxLimit (200) and symbolsearch.OutlineFileCap (48) stay enforced.
	// 3. projectsource.DefinitionSearchHitCap (200) remains independent and intact.
	if OutlineFileCap != 48 || MaxLimit != 200 || projectsource.DefinitionSearchHitCap != 200 {
		t.Fatalf("unexpected caps: OutlineFileCap=%d MaxLimit=%d DefinitionSearchHitCap=%d",
			OutlineFileCap, MaxLimit, projectsource.DefinitionSearchHitCap)
	}

	files := make(map[string]string, 64)
	for i := range 64 {
		var b strings.Builder
		fmt.Fprintf(&b, "package p%02d\n\n", i)
		for j := range 4 {
			fmt.Fprintf(&b, "func CapTarget_%02d_%d() {}\n", i, j)
		}
		files[fmt.Sprintf("pkg_%02d/file.go", i)] = b.String()
	}
	p := symbolSearchFixture(t, files)

	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })

	ctx := context.Background()
	ext := projectsource.DefaultDeclarationExtractor()
	catRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}

	// Warm the persistent declaration inventory completely (>250 rows across 64 files).
	warm, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: p.ID,
		Root:      catRoot,
		Prefix:    "CapTarget_",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm inventory", err)
	if len(warm.Rows) != 256 || warm.Incomplete || warm.Limited {
		t.Fatalf("complete inventory = %d rows incomplete=%v limited=%v, want 256 complete", len(warm.Rows), warm.Incomplete, warm.Limited)
	}

	// Wire indexed declarations into symbolsearch.Run; live discovery must NOT be called.
	liveCalls := 0
	liveSearch := func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		liveCalls++
		return testDeclarationSearch(ctx, q)
	}
	indexedLookup := func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) (IndexedDeclarations, bool, error) {
		res, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
			ProjectID: p.ID,
			Root:      catRoot,
			Extractor: ext,
			WarmOnly:  true,
		})
		if err != nil || res.Unscanned {
			return IndexedDeclarations{}, false, err
		}
		out := make([]IndexedDeclaration, 0, len(res.Rows))
		for _, r := range res.Rows {
			out = append(out, IndexedDeclaration{
				RootID: catRoot.ID,
				Path:   r.Path,
				Line:   r.Line,
				Name:   r.Name,
				Kind:   projectsource.SourceSymbolKind(r.Kind),
			})
		}
		return IndexedDeclarations{Rows: out}, true, nil
	}

	got, err := Run(ctx, p, Request{
		Query:               "CapTarget",
		Limit:               500, // exceeds MaxLimit -> clamped to MaxLimit (200)
		IndexedDeclarations: indexedLookup,
	}, liveSearch)
	testutil.FailErr(t, "indexed symbolsearch", err)
	if liveCalls != 0 {
		t.Fatalf("live discovery called %d times, want 0 when inventory is warm", liveCalls)
	}
	if len(got.Symbols) != MaxLimit || !got.Limited || got.Incomplete() {
		t.Fatalf("symbols=%d limited=%v incomplete=%v, want %d limited=true incomplete=false",
			len(got.Symbols), got.Limited, got.Incomplete(), MaxLimit)
	}
	// Verify OutlineFileCap (48) bounded signature file reads.
	sigFiles := map[string]bool{}
	for _, m := range got.Symbols {
		if m.Signature != "" {
			sigFiles[m.Path] = true
		}
	}
	if len(sigFiles) > OutlineFileCap {
		t.Fatalf("signature reads touched %d files, exceeds OutlineFileCap=%d", len(sigFiles), OutlineFileCap)
	}
}

func TestSymbolSearchIndexedRankingMatchesLiveAndFallsBackWhenCold(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{
		"names.go": "package p\n\nfunc xcfgx() {}\n\nfunc LoadCfg() {}\n\nfunc CfgLoader() {}\n\nfunc Cfg() {}\n\nfunc cfg() {}\n\nfunc CacheFileGroup() {}\n",
	})
	ctx := context.Background()

	// 1) Cold fallback: IndexedDeclarations reports files left to scan -> live discovery runs.
	liveCalls := 0
	liveSearch := func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		liveCalls++
		return testDeclarationSearch(ctx, q)
	}
	coldRes, err := Run(ctx, p, Request{
		Query:            "cfg",
		Wall:             testSymbolWall,
		AbbreviationWall: testSymbolWall,
		IndexedDeclarations: func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) (IndexedDeclarations, bool, error) {
			return IndexedDeclarations{}, false, nil
		},
	}, liveSearch)
	testutil.FailErr(t, "cold fallback", err)
	if liveCalls == 0 {
		t.Fatalf("expected live discovery fallback when indexed inventory is cold")
	}

	// 2) Warm indexed lookup: ranking, highlights, and signatures must match live discovery identically.
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	ext := projectsource.DefaultDeclarationExtractor()
	catRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
	_, err = cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: p.ID,
		Root:      catRoot,
		Extractor: ext,
	})
	testutil.FailErr(t, "warm names.go", err)

	indexedRes, err := Run(ctx, p, Request{
		Query: "cfg",
		IndexedDeclarations: func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) (IndexedDeclarations, bool, error) {
			res, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
				ProjectID: p.ID,
				Root:      catRoot,
				Extractor: ext,
				WarmOnly:  true,
			})
			if err != nil || res.Unscanned {
				return IndexedDeclarations{}, false, err
			}
			out := make([]IndexedDeclaration, 0, len(res.Rows))
			for _, r := range res.Rows {
				out = append(out, IndexedDeclaration{
					RootID: catRoot.ID,
					Path:   r.Path,
					Line:   r.Line,
					Name:   r.Name,
					Kind:   projectsource.SourceSymbolKind(r.Kind),
				})
			}
			return IndexedDeclarations{Rows: out}, true, nil
		},
	}, testDeclarationSearch)
	testutil.FailErr(t, "indexed names.go", err)

	if !reflect.DeepEqual(symbolNames(indexedRes.Symbols), symbolNames(coldRes.Symbols)) {
		t.Fatalf("indexed ranking = %v\nlive ranking    = %v", symbolNames(indexedRes.Symbols), symbolNames(coldRes.Symbols))
	}
	for i := range indexedRes.Symbols {
		if !reflect.DeepEqual(indexedRes.Symbols[i].Highlights, coldRes.Symbols[i].Highlights) {
			t.Fatalf("highlights mismatch at %d: %v vs %v", i, indexedRes.Symbols[i].Highlights, coldRes.Symbols[i].Highlights)
		}
		if indexedRes.Symbols[i].Signature != coldRes.Symbols[i].Signature {
			t.Fatalf("signature mismatch at %d: %q vs %q", i, indexedRes.Symbols[i].Signature, coldRes.Symbols[i].Signature)
		}
	}
}

func TestSymbolSearchIndexedCancellationWallTruncationAndStaleFallback(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{
		"a.go": "package main\n\nfunc Foo() {}\nfunc FooTwo() {}\nfunc FooThree() {}\n",
	})
	root := p.SourceRoots()[0]
	liveLookup := func(_ context.Context, _ []projectsource.DeclarationSearchRoot, _ string, _, _ bool) (IndexedDeclarations, bool, error) {
		return IndexedDeclarations{Rows: []IndexedDeclaration{
			{RootID: root.ID, Path: "a.go", Line: 3, Name: "Foo", Kind: projectsource.SourceSymbolKindFunction},
			{RootID: root.ID, Path: "a.go", Line: 4, Name: "FooTwo", Kind: projectsource.SourceSymbolKindFunction},
			{RootID: root.ID, Path: "a.go", Line: 5, Name: "FooThree", Kind: projectsource.SourceSymbolKindFunction},
		}}, true, nil
	}

	// 1. Truncation: Limit=1 must return Limited=true and 1 symbol.
	truncRes, err := Run(context.Background(), p, Request{
		Query:               "Foo",
		Limit:               1,
		IndexedDeclarations: liveLookup,
	}, testDeclarationSearch)
	testutil.FailErr(t, "truncation run", err)
	if !truncRes.Limited || len(truncRes.Symbols) != 1 || truncRes.Incomplete() {
		t.Fatalf("truncation = limited=%v len=%d incomplete=%v, want limited=true len=1 incomplete=false",
			truncRes.Limited, len(truncRes.Symbols), truncRes.Incomplete())
	}

	// 2. Cancellation after lookup during hydration must propagate context.Canceled (never Incomplete=false).
	ctxCancel, cancel := context.WithCancel(context.Background())
	_, cancelErr := Run(ctxCancel, p, Request{
		Query: "Foo",
		IndexedDeclarations: func(lCtx context.Context, roots []projectsource.DeclarationSearchRoot, q string, exact, cs bool) (IndexedDeclarations, bool, error) {
			rows, ok, lErr := liveLookup(lCtx, roots, q, exact, cs)
			cancel()
			return rows, ok, lErr
		},
	}, testDeclarationSearch)
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("post-lookup cancel err = %v, want context.Canceled", cancelErr)
	}

	// 3. Actual wall exhaustion during lookup must return Incomplete() with DeclarationTimeBudget.
	wallRes, err := Run(context.Background(), p, Request{
		Query: "Foo",
		Wall:  10 * time.Millisecond,
		IndexedDeclarations: func(lCtx context.Context, _ []projectsource.DeclarationSearchRoot, _ string, _, _ bool) (IndexedDeclarations, bool, error) {
			<-lCtx.Done()
			return IndexedDeclarations{}, false, lCtx.Err()
		},
	}, testDeclarationSearch)
	testutil.FailErr(t, "wall exhaustion run", err)
	if !wallRes.Incomplete() || len(wallRes.Symbols) != 0 || len(wallRes.Coverage.Gaps) != 1 || wallRes.Coverage.Gaps[0].Reason != projectsource.DeclarationTimeBudget {
		t.Fatalf("wall exhaustion = incomplete=%v len=%d gaps=%+v, want incomplete=true len=0 DeclarationTimeBudget",
			wallRes.Incomplete(), len(wallRes.Symbols), wallRes.Coverage.Gaps)
	}

	// 3b. Wall exhaustion during indexed row filtering must also report DeclarationTimeBudget.
	synctest.Test(t, func(t *testing.T) {
		manyRows := make([]IndexedDeclaration, 300)
		for i := range manyRows {
			manyRows[i] = IndexedDeclaration{RootID: root.ID, Path: "a.go", Line: i + 1, Name: "Foo", Kind: projectsource.SourceSymbolKindFunction}
		}
		loopWallRes, err := Run(context.Background(), p, Request{
			Query: "Foo",
			Wall:  10 * time.Millisecond,
			IndexedDeclarations: func(_ context.Context, _ []projectsource.DeclarationSearchRoot, _ string, _, _ bool) (IndexedDeclarations, bool, error) {
				return IndexedDeclarations{Rows: manyRows}, true, nil
			},
			Admits: func(_, _, _ string) bool {
				time.Sleep(time.Millisecond)
				return true
			},
		}, testDeclarationSearch)
		testutil.FailErr(t, "row-loop wall exhaustion run", err)
		if !loopWallRes.Incomplete() || len(loopWallRes.Symbols) != 0 || len(loopWallRes.Coverage.Gaps) != 1 || loopWallRes.Coverage.Gaps[0].Reason != projectsource.DeclarationTimeBudget {
			t.Fatalf("row-loop wall exhaustion = incomplete=%v len=%d gaps=%+v, want incomplete=true len=0 DeclarationTimeBudget",
				loopWallRes.Incomplete(), len(loopWallRes.Symbols), loopWallRes.Coverage.Gaps)
		}
	})

	// 4. Same-line rename Foo -> FooBar before watcher delivery: whole-identifier
	// check must reject cached "Foo" and fall back to live outline ("FooBar").
	testutil.FailErr(t, "rename Foo->FooBar", os.WriteFile(filepath.Join(root.Path, "a.go"), []byte("package main\n\nfunc FooBar() {}\n"), 0o600))
	renameRes, err := Run(context.Background(), p, Request{
		Query:               "Foo",
		Exact:               true,
		IndexedDeclarations: liveLookup,
	}, testDeclarationSearch)
	testutil.FailErr(t, "same-line rename fallback", err)
	for _, s := range renameRes.Symbols {
		if s.Name == "Foo" {
			t.Fatalf("stale Foo served after same-line rename to FooBar: %+v", renameRes.Symbols)
		}
	}

	// 5. Zero-byte live overwrite before watcher delivery: must NOT bypass
	// validation via content != "" and must fall back cleanly (0 symbols).
	testutil.FailErr(t, "zero-byte overwrite", os.WriteFile(filepath.Join(root.Path, "a.go"), []byte{}, 0o600))
	zeroRes, err := Run(context.Background(), p, Request{
		Query:               "Foo",
		IndexedDeclarations: liveLookup,
	}, testDeclarationSearch)
	testutil.FailErr(t, "zero-byte overwrite fallback", err)
	if len(zeroRes.Symbols) != 0 {
		t.Fatalf("stale symbols served after zero-byte overwrite: %+v", zeroRes.Symbols)
	}

	// 6. Outline wall exhaustion BEFORE a stale second hit must NOT publish the
	// unverified stale second hit — only verified hits are retained with Incomplete=true.
	p2 := symbolSearchFixture(t, map[string]string{
		"a.go": "package main\n\nfunc WallHitOne() {}\n",
		"b.go": "package main\n\nfunc RenamedOnDisk() {}\n",
	})
	root2 := p2.SourceRoots()[0]
	var verifyCalls int
	wallTwoLookup := func(_ context.Context, _ []projectsource.DeclarationSearchRoot, _ string, _, _ bool) (IndexedDeclarations, bool, error) {
		return IndexedDeclarations{Rows: []IndexedDeclaration{
			{RootID: root2.ID, Path: "a.go", Line: 3, Name: "WallHitOne", Kind: projectsource.SourceSymbolKindFunction, RevisionKey: "rev-a"},
			{RootID: root2.ID, Path: "b.go", Line: 3, Name: "WallHitStaleTwo", Kind: projectsource.SourceSymbolKindFunction, RevisionKey: "rev-b-stale"},
		}}, true, nil
	}
	synctest.Test(t, func(t *testing.T) {
		exhaustRes, err := Run(context.Background(), p2, Request{
			Query:               "WallHit",
			OutlineWall:         25 * time.Millisecond,
			IndexedDeclarations: wallTwoLookup,
			VerifyIndexedRevision: func(_, rel, _ string) bool {
				verifyCalls++
				if rel == "a.go" {
					time.Sleep(40 * time.Millisecond) // advance virtual time between hits
					return true
				}
				return false
			},
		}, testDeclarationSearch)
		testutil.FailErr(t, "outline wall exhaustion before stale second hit", err)
		if verifyCalls != 1 || !exhaustRes.Incomplete() || len(exhaustRes.Symbols) != 1 || exhaustRes.Symbols[0].Name != "WallHitOne" ||
			len(exhaustRes.Coverage.Gaps) != 1 || exhaustRes.Coverage.Gaps[0].Reason != projectsource.DeclarationTimeBudget {
			t.Fatalf("outline wall exhaustion = incomplete=%v syms=%+v gaps=%+v, want incomplete=true with only WallHitOne and DeclarationTimeBudget",
				exhaustRes.Incomplete(), exhaustRes.Symbols, exhaustRes.Coverage.Gaps)
		}

	})

	// 7. Cancellation during the last file read must propagate context.Canceled.
	ctxLast, cancelLast := context.WithCancel(context.Background())
	_, lastCancelErr := Run(ctxLast, p2, Request{
		Query:               "WallHitOne",
		IndexedDeclarations: wallTwoLookup,
		VerifyIndexedRevision: func(_, _, _ string) bool {
			cancelLast()
			return true
		},
	}, testDeclarationSearch)
	if !errors.Is(lastCancelErr, context.Canceled) {
		t.Fatalf("cancel during last read err = %v, want context.Canceled", lastCancelErr)
	}
}
