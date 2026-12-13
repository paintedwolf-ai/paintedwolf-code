package symbolsearch

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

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
	indexedLookup := func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) ([]IndexedDeclaration, bool, error) {
		res, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
			ProjectID: p.ID,
			Root:      catRoot,
			Extractor: ext,
			WarmOnly:  true,
		})
		if err != nil || res.Incomplete {
			return nil, false, err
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
		return out, true, nil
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
	if len(got.Symbols) != MaxLimit || !got.Limited || got.Incomplete {
		t.Fatalf("symbols=%d limited=%v incomplete=%v, want %d limited=true incomplete=false",
			len(got.Symbols), got.Limited, got.Incomplete, MaxLimit)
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

	// 1) Cold fallback: IndexedDeclarations returns complete=false -> live discovery runs.
	liveCalls := 0
	liveSearch := func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		liveCalls++
		return testDeclarationSearch(ctx, q)
	}
	coldRes, err := Run(ctx, p, Request{
		Query:            "cfg",
		Wall:             testSymbolWall,
		AbbreviationWall: testSymbolWall,
		IndexedDeclarations: func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) ([]IndexedDeclaration, bool, error) {
			return nil, false, nil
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
		IndexedDeclarations: func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) ([]IndexedDeclaration, bool, error) {
			res, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
				ProjectID: p.ID,
				Root:      catRoot,
				Extractor: ext,
				WarmOnly:  true,
			})
			if err != nil || res.Incomplete {
				return nil, false, err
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
			return out, true, nil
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
