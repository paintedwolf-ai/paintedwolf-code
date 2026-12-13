package sourcecatalog

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func collectAllCandidates(t *testing.T, ctx context.Context, it *PathCandidateIterator) []PathCandidate {
	t.Helper()
	var out []PathCandidate
	for {
		page, err := it.NextPage(ctx)
		testutil.FailErr(t, "read candidate page", err)
		if len(page) == 0 {
			return out
		}
		out = append(out, page...)
	}
}

func candidatePaths(candidates []PathCandidate) []string {
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.Path
	}
	return out
}

func TestDeriveEntryKindRequiresPositiveEvidence(t *testing.T) {
	cases := []struct {
		name           string
		regular        bool
		isDir          bool
		isSymlink      bool
		mode           uint32
		parentObserved bool
		want           EntryKind
	}{
		{name: "unobserved parent hides regular", regular: true, parentObserved: false, want: EntryKindUnknown},
		{name: "unobserved parent hides dir", isDir: true, parentObserved: false, want: EntryKindUnknown},
		{name: "omitted regular bit does not prove dir or link", regular: false, isDir: false, isSymlink: false, mode: 0, parentObserved: true, want: EntryKindUnknown},
		{name: "positive regular", regular: true, mode: 0o644, parentObserved: true, want: EntryKindRegular},
		{name: "positive dir", isDir: true, mode: uint32(os.ModeDir | 0o755), parentObserved: true, want: EntryKindDir},
		{name: "symlink to file", isSymlink: true, mode: uint32(os.ModeSymlink | 0o777), parentObserved: true, want: EntryKindSymlink},
		{name: "symlink to dir stays symlink", isSymlink: true, isDir: true, mode: uint32(os.ModeSymlink | 0o777), parentObserved: true, want: EntryKindSymlink},
		{name: "named pipe is other", mode: uint32(os.ModeNamedPipe | 0o644), parentObserved: true, want: EntryKindOther},
	}
	for _, tc := range cases {
		if got := DeriveEntryKind(tc.regular, tc.isDir, tc.isSymlink, tc.mode, tc.parentObserved); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestPathCandidatesOrderPunctuationSiblingsByComponent(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "punct-root", Path: t.TempDir()}
	for _, rel := range []string{
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	} {
		writeTreeTestFile(t, root.Path, rel, "x")
	}
	reader := readyIndex(t, c, root)

	wantAll := []string{
		".",
		"a",
		"a/b",
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	}

	// Verify streaming DFS mode with small pages (PageSize=2).
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open dfs candidates", err)
	defer func() { _ = it.Close() }()
	gotAll := candidatePaths(collectAllCandidates(t, t.Context(), it))
	if !slices.Equal(gotAll, wantAll) {
		t.Fatalf("dfs order mismatch:\ngot:  %v\nwant: %v", gotAll, wantAll)
	}

	// Verify selective predicate mode preserves exact component traversal order.
	selIt, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{"b"},
		LiteralsCaseSensitive: true,
		PageSize:              2,
	})
	testutil.FailErr(t, "open selective candidates", err)
	defer func() { _ = selIt.Close() }()
	gotSel := candidatePaths(collectAllCandidates(t, t.Context(), selIt))
	wantSel := []string{
		"a/b",
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	}
	if !slices.Equal(gotSel, wantSel) {
		t.Fatalf("selective order mismatch:\ngot:  %v\nwant: %v", gotSel, wantSel)
	}
}

func TestPathCandidatesPredicatesAndResidualSafety(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "pred-root", Path: t.TempDir()}
	for _, rel := range []string{
		"src/Alpha.go",
		"src/alpha_test.go",
		"src/nested/beta.txt",
		"docs/Älpha.SQL",
		".hidden/secret.txt",
		".paintedwolf/rules.yaml",
	} {
		writeTreeTestFile(t, root.Path, rel, "content")
	}
	reader := readyIndex(t, c, root)

	// Exact basename (ASCII case-insensitive).
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:         "alpha.go",
		BasenameCaseSensitive: false,
	})
	testutil.FailErr(t, "basename exact", err)
	got := candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close exact", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"src/Alpha.go"}) {
		t.Fatalf("basename exact: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Basename prefix + subtree + kind filter.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix:         "src",
		BasenamePrefix:        "alpha",
		BasenameCaseSensitive: false,
		Kinds:                 []EntryKind{EntryKindRegular},
	})
	testutil.FailErr(t, "basename prefix", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close prefix", it.Close())
	if !slices.Equal(got, []string{"src/Alpha.go", "src/alpha_test.go"}) {
		t.Fatalf("basename prefix got=%v", got)
	}

	// Simple ASCII subsequence screening.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                    FileScope{Audience: HumanAudience, IncludeHidden: true},
		Subsequence:              "snb",
		SubsequenceCaseSensitive: false,
	})
	testutil.FailErr(t, "subsequence", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close subsequence", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"src/nested/beta.txt"}) {
		t.Fatalf("subsequence: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Non-ASCII case-insensitive query cannot prove exclusion -> broadens scan, keeps Älpha.SQL.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:         "älpha.sql",
		BasenameCaseSensitive: false,
	})
	testutil.FailErr(t, "non-ascii case-insensitive", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close non-ascii", it.Close())
	if it.Proof().ProvenExclusion {
		t.Fatal("expected ProvenExclusion=false for non-ASCII case-insensitive basename")
	}
	if !slices.Contains(got, "docs/Älpha.SQL") {
		t.Fatalf("broadened scan dropped non-ASCII file: %v", got)
	}

	// Agent audience excludes .paintedwolf metadata; IncludeHidden=false excludes .hidden
	// while still descending from root "." into visible directories.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: AgentAudience, IncludeHidden: true},
		Kinds: []EntryKind{EntryKindRegular},
	})
	testutil.FailErr(t, "agent scope", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close agent scope", it.Close())
	if slices.Contains(got, ".paintedwolf/rules.yaml") || !slices.Contains(got, ".hidden/secret.txt") {
		t.Fatalf("agent scope unexpected paths: %v", got)
	}

	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: AgentAudience, IncludeHidden: false},
	})
	testutil.FailErr(t, "agent visible scope", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close agent visible scope", it.Close())
	if !slices.Contains(got, ".") || !slices.Contains(got, "src/Alpha.go") || slices.Contains(got, ".hidden/secret.txt") || slices.Contains(got, ".paintedwolf/rules.yaml") {
		t.Fatalf("agent visible scope unexpected paths: %v", got)
	}

	// Unrepresentable query surfaces FrontierUnrepresentableQuery.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:           FileScope{Audience: HumanAudience, IncludeHidden: true},
		Unrepresentable: true,
	})
	testutil.FailErr(t, "unrepresentable", err)
	defer func() { _ = it.Close() }()
	if it.Proof().ProvenExclusion {
		t.Fatal("expected ProvenExclusion=false for unrepresentable query")
	}
	hasUnrep := false
	for _, f := range it.Frontier() {
		if f.Reason == FrontierUnrepresentableQuery {
			hasUnrep = true
		}
	}
	if !hasUnrep {
		t.Fatalf("expected FrontierUnrepresentableQuery in %+v", it.Frontier())
	}
}

func TestPathCandidatesUnionWithFrontierMatchesExhaustiveWalkAcrossMutations(t *testing.T) {
	rootPath := t.TempDir()
	c := New()
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })

	unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == rootPath && event.Kind == repochange.WorktreeChanged {
			c.InvalidateRoot(rootPath, event.Paths...)
		}
	})
	t.Cleanup(unbind)
	repochangetest.Watch(t, rootPath)

	root := Root{ID: "union-root", Path: rootPath}
	writeIndexFile(t, rootPath, "src/main.go", "package main\n")
	writeIndexFile(t, rootPath, "src/sub/util.go", "package sub\n")
	writeIndexFile(t, rootPath, ".hidden/cfg.toml", "k=1\n")
	writeIndexFile(t, rootPath, ".paintedwolf/rules.yaml", "rules: []\n")
	testutil.FailErr(t, "symlink file", os.Symlink("main.go", filepath.Join(rootPath, "src", "link_main.go")))
	testutil.FailErr(t, "symlink dir", os.Symlink("sub", filepath.Join(rootPath, "src", "link_sub")))

	verifyUnion := func(stage string, scope FileScope) {
		t.Helper()
		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{Scope: scope})
		testutil.FailErr(t, stage+": open candidates", err)
		defer func() { _ = it.Close() }()

		cands := collectAllCandidates(t, t.Context(), it)
		gotSet := make(map[string]EntryKind, len(cands))
		for _, cand := range cands {
			gotSet[cand.Path] = cand.Kind
		}

		// Walk every live frontier scope via ordinary filesystem discovery.
		err = it.VisitFrontier(t.Context(), func(f LiveFrontierScope) error {
			walkRoot := filepath.Join(rootPath, filepath.FromSlash(f.Path))
			if f.Path == "." {
				walkRoot = rootPath
			}
			_ = filepath.WalkDir(walkRoot, func(abs string, d fs.DirEntry, walkErr error) error {
				rel, relErr := filepath.Rel(rootPath, abs)
				if relErr != nil {
					return nil
				}
				rel = filepath.ToSlash(rel)
				if rel != "." && skippedIndexPath(rel) {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !scope.IncludeHidden && rel != "." && hiddenIndexPath(rel) {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if scope.Audience != HumanAudience && rel != "." && agentMetadataPath(rel) {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if walkErr != nil {
					if _, exists := gotSet[rel]; !exists {
						gotSet[rel] = EntryKindDir
					}
					return nil
				}
				info, statErr := os.Lstat(abs)
				if statErr != nil {
					return nil
				}
				gotSet[rel] = DeriveEntryKind(
					info.Mode().IsRegular(),
					info.IsDir(),
					info.Mode()&os.ModeSymlink != 0,
					uint32(info.Mode()),
					true,
				)
				return nil
			})
			return nil
		})
		testutil.FailErr(t, stage+": visit frontier", err)

		// Exhaustive live walk reference.
		wantSet := make(map[string]EntryKind)
		_ = filepath.WalkDir(rootPath, func(abs string, d fs.DirEntry, walkErr error) error {
			rel, relErr := filepath.Rel(rootPath, abs)
			if relErr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if rel != "." && skippedIndexPath(rel) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !scope.IncludeHidden && rel != "." && hiddenIndexPath(rel) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if scope.Audience != HumanAudience && rel != "." && agentMetadataPath(rel) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if walkErr != nil {
				wantSet[rel] = EntryKindDir
				return nil
			}
			info, statErr := os.Lstat(abs)
			if statErr != nil {
				return nil
			}
			wantSet[rel] = DeriveEntryKind(
				info.Mode().IsRegular(),
				info.IsDir(),
				info.Mode()&os.ModeSymlink != 0,
				uint32(info.Mode()),
				true,
			)
			return nil
		})

		for p, wantKind := range wantSet {
			gotKind, ok := gotSet[p]
			if !ok {
				t.Errorf("%s: missing path %q (want kind %s)", stage, p, wantKind)
			} else if gotKind != wantKind && gotKind != EntryKindUnknown {
				t.Errorf("%s: path %q kind=%s want=%s", stage, p, gotKind, wantKind)
			}
		}
		for p := range gotSet {
			if _, ok := wantSet[p]; !ok {
				t.Errorf("%s: extra path %q in catalog+frontier union", stage, p)
			}
		}
	}

	humanAll := FileScope{Audience: HumanAudience, IncludeHidden: true}
	agentVis := FileScope{Audience: AgentAudience, IncludeHidden: false}

	// Stage 1: initial settled tree.
	waitIndex(t, c, root)
	verifyUnion("initial-human", humanAll)
	verifyUnion("initial-agent-visible", agentVis)

	// Stage 2: create + rename + delete.
	writeIndexFile(t, rootPath, "src/created.go", "package src\n")
	testutil.FailErr(t, "rename", os.Rename(filepath.Join(rootPath, "src/sub/util.go"), filepath.Join(rootPath, "src/sub/renamed.go")))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(rootPath, "src/main.go")))
	c.InvalidateRoot(rootPath, "src", "src/sub")
	waitIndex(t, c, root)
	verifyUnion("mutated-human", humanAll)

	// Stage 3: unreadable directory (fault) on unix when not root.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		refusedDir := filepath.Join(rootPath, "locked")
		writeIndexFile(t, rootPath, "locked/inner.txt", "secret")
		testutil.FailErr(t, "chmod locked", os.Chmod(refusedDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(refusedDir, 0o755) })
		c.InvalidateRoot(rootPath, ".", "locked")
		waitIndex(t, c, root)

		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
			Scope:         humanAll,
			SubtreePrefix: "locked",
		})
		testutil.FailErr(t, "open with locked dir", err)
		frontier := it.Frontier()
		testutil.FailErr(t, "close locked it", it.Close())
		foundFault := false
		for _, f := range frontier {
			if f.Path == "locked" && f.Reason == FrontierFault {
				foundFault = true
			}
		}
		if !foundFault {
			t.Fatalf("expected locked dir fault in frontier, got %+v", frontier)
		}
		verifyUnion("locked-dir", humanAll)
		testutil.FailErr(t, "restore locked", os.Chmod(refusedDir, 0o755))
	}
}

func TestScopeCoverageProofSurfacesWatcherGapInvalidationWarmingAndDetach(t *testing.T) {
	// 1. Unwatched root -> FrontierWatcherGap.
	cUnwatched, unwatchedRoot := indexFixture(t)
	writeIndexFile(t, unwatchedRoot.Path, "a.go", "package a\n")
	unwatchedReader := waitIndex(t, cUnwatched, unwatchedRoot)
	itUnwatched, err := unwatchedReader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open unwatched", err)
	if itUnwatched.Proof().WatcherComplete || itUnwatched.Proof().Clean() {
		t.Fatalf("unwatched root claimed clean proof: %+v", itUnwatched.Proof())
	}
	if len(itUnwatched.Frontier()) == 0 || itUnwatched.Frontier()[0].Reason != FrontierWatcherGap {
		t.Fatalf("unwatched root frontier=%+v want FrontierWatcherGap", itUnwatched.Frontier())
	}
	testutil.FailErr(t, "close unwatched it", itUnwatched.Close())

	// 2. Watched + settled root -> Clean proof, empty frontier, then stale negative + detach.
	rootPath := t.TempDir()
	c := New()
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain watched", c.Drain(context.Background())) })
	repochangetest.Watch(t, rootPath)
	root := Root{ID: "proof-root", Path: rootPath}
	writeIndexFile(t, rootPath, "src/a.go", "package src\n")
	testutil.FailErr(t, "symlink", os.Symlink("a.go", filepath.Join(rootPath, "src/link.go")))
	reader := waitIndex(t, c, root)

	itClean, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open clean", err)
	if !itClean.Proof().Clean() || len(itClean.Frontier()) != 0 {
		t.Fatalf("settled watched root not clean: proof=%+v frontier=%+v", itClean.Proof(), itClean.Frontier())
	}
	testutil.FailErr(t, "close clean", itClean.Close())

	// FollowSymlinks surfaces FrontierSymlinkBoundary.
	itSym, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:          FileScope{Audience: HumanAudience, IncludeHidden: true},
		FollowSymlinks: true,
	})
	testutil.FailErr(t, "open follow symlinks", err)
	if len(itSym.Frontier()) != 1 || itSym.Frontier()[0].Path != "src/link.go" || itSym.Frontier()[0].Reason != FrontierSymlinkBoundary {
		t.Fatalf("symlink frontier=%+v", itSym.Frontier())
	}
	testutil.FailErr(t, "close sym", itSym.Close())

	// Stale negative: mutate and invalidate "src" while keeping old pinned reader.
	writeIndexFile(t, rootPath, "src/b.go", "package src\n")
	c.InvalidateRoot(rootPath, "src")
	proofAfterInv, frontierAfterInv, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after invalidation", err)
	if proofAfterInv.Clean() || len(frontierAfterInv) == 0 {
		t.Fatalf("expected invalidation frontier on pinned reader: proof=%+v frontier=%+v", proofAfterInv, frontierAfterInv)
	}

	// Root detach -> FrontierDetached on pinned reader.
	testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), rootPath))
	proofDetached, frontierDetached, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after detach", err)
	if !proofDetached.Retired || proofDetached.Clean() {
		t.Fatalf("expected retired proof after detach: %+v", proofDetached)
	}
	hasDetached := false
	for _, f := range frontierDetached {
		if f.Reason == FrontierDetached {
			hasDetached = true
		}
	}
	if !hasDetached {
		t.Fatalf("expected FrontierDetached in %+v", frontierDetached)
	}
	testutil.FailErr(t, "close pinned reader", reader.Close())

	// 3. Cold/warming root -> frontier-only iterator with FrontierIncompleteGeneration.
	cWarm, warmRoot := indexFixture(t)
	writeIndexFile(t, warmRoot.Path, "src/a.go", "package src\n")
	cWarm.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceDirectory: {Total: 1, PerLane: 1},
		backgroundwork.ResourceMetadata:  {Total: 2, PerLane: 1},
		backgroundwork.ResourceIO:        {Total: 1},
		backgroundwork.ResourceCPU:       {Total: 2},
	})
	hold, err := cWarm.Trees.broker.Acquire(t.Context(), backgroundwork.Request{
		Key: "hold-warm", Lane: warmRoot.Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory},
	})
	testutil.FailErr(t, "hold directory lease", err)
	defer hold()
	itWarm, status, err := cWarm.Trees.OpenPathCandidates(t.Context(), "p", warmRoot, 0, PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open warming candidates", err)
	if status.State == StateReady {
		t.Fatalf("expected non-ready status while held, got %+v", status)
	}
	if len(itWarm.Frontier()) != 1 || itWarm.Frontier()[0].Reason != FrontierIncompleteGeneration {
		t.Fatalf("warming frontier=%+v want FrontierIncompleteGeneration", itWarm.Frontier())
	}
	if cands := collectAllCandidates(t, t.Context(), itWarm); len(cands) != 0 {
		t.Fatalf("warming iterator returned %d candidates", len(cands))
	}
	testutil.FailErr(t, "close warm it", itWarm.Close())
}

func TestPathCandidatesZeroNewFullPassesAndSeparateTelemetry(t *testing.T) {
	c, root := indexFixture(t)
	root.ID = "cand-telemetry-root"
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	waitIndex(t, c, root)

	walks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(root.ID), catalogWalksFull.Count(root.ID), catalogWalksCompleted.Count(root.ID)
	}
	s0, f0, c0 := walks()
	if s0 != 1 || f0 != 1 || c0 != 1 {
		t.Fatalf("initial walks=(%d,%d,%d) want (1,1,1)", s0, f0, c0)
	}

	beforeWork, err := c.Trees.ProductWorkCounters(t.Context(), "p", root)
	testutil.FailErr(t, "product counters before", err)
	beforeExamined := catalogQueryRowsExamined.Count(root.ID)
	beforeFrontier := catalogFrontierVisits.Count(root.ID)

	// Warm lookup: zero new catalog walks, increments QueryRowsExamined.
	it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, time.Second, PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{".go"},
		LiteralsCaseSensitive: true,
	})
	testutil.FailErr(t, "warm open candidates", err)
	got := collectAllCandidates(t, t.Context(), it)
	if len(got) != 2 {
		t.Fatalf("warm lookup got %d candidates, want 2", len(got))
	}
	err = it.VisitFrontier(t.Context(), func(LiveFrontierScope) error { return nil })
	testutil.FailErr(t, "visit frontier", err)
	stats := it.Stats()
	testutil.FailErr(t, "close warm it", it.Close())

	s1, f1, c1 := walks()
	if s1 != s0 || f1 != f0 || c1 != c0 {
		t.Fatalf("warm lookup triggered catalog walk: before=(%d,%d,%d) after=(%d,%d,%d)", s0, f0, c0, s1, f1, c1)
	}
	afterWork, err := c.Trees.ProductWorkCounters(t.Context(), "p", root)
	testutil.FailErr(t, "product counters after", err)
	if stats.QueryRowsExamined == 0 || afterWork.QueryRowsExamined <= beforeWork.QueryRowsExamined {
		t.Fatalf("expected QueryRowsExamined > 0: stats=%+v before=%d after=%d", stats, beforeWork.QueryRowsExamined, afterWork.QueryRowsExamined)
	}
	if catalogQueryRowsExamined.Count(root.ID) <= beforeExamined {
		t.Fatalf("global catalog_query_rows_examined did not increment")
	}
	if stats.FrontierVisits == 0 || afterWork.FrontierVisits <= beforeWork.FrontierVisits || catalogFrontierVisits.Count(root.ID) <= beforeFrontier {
		t.Fatalf("expected FrontierVisits > 0: stats=%+v work=%+v", stats, afterWork)
	}

	// Ordinary named invalidation: zero new full passes.
	writeIndexFile(t, root.Path, "src/c.go", "package src\n")
	c.InvalidateRoot(root.Path, "src")
	waitIndex(t, c, root)
	s2, f2, c2 := walks()
	if s2 != s0+1 || f2 != f0 || c2 != c0+1 {
		t.Fatalf("named invalidation walks=(%d,%d,%d) want (%d,%d,%d)", s2, f2, c2, s0+1, f0, c0+1)
	}
}

func TestPathCandidatesConcurrentReadersAndCancellation(t *testing.T) {
	c, root := indexFixture(t)
	for i := range 30 {
		writeIndexFile(t, root.Path, path.Join("pkg", "file_"+string(rune('a'+i%26))+".go"), "package pkg\n")
	}
	waitIndex(t, c, root)

	// Cancellation mid-iteration returns context.Canceled.
	ctx, cancel := context.WithCancel(t.Context())
	it, _, err := c.Trees.OpenPathCandidates(ctx, "p", root, time.Second, PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open cancellable", err)
	page, err := it.NextPage(ctx)
	testutil.FailErr(t, "first page before cancel", err)
	if len(page) != 2 {
		t.Fatalf("first page len=%d want 2", len(page))
	}
	cancel()
	if _, err := it.NextPage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after cancel, got %v", err)
	}
	testutil.FailErr(t, "close cancelled", it.Close())

	// Concurrent readers + writer invalidation under -race.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 5 {
				q := PathCandidateQuery{
					Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
					PageSize: 4,
				}
				if (id+iter)%2 == 1 {
					q.RequiredLiterals = []string{"file_"}
					q.LiteralsCaseSensitive = true
				}
				rIt, _, openErr := c.Trees.OpenPathCandidates(t.Context(), "p", root, time.Second, q)
				if openErr != nil {
					t.Errorf("reader %d open: %v", id, openErr)
					return
				}
				for {
					p, nextErr := rIt.NextPage(t.Context())
					if nextErr != nil {
						t.Errorf("reader %d next: %v", id, nextErr)
						break
					}
					if len(p) == 0 {
						break
					}
				}
				_ = rIt.Frontier()
				_ = rIt.Close()
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 3 {
			writeIndexFile(t, root.Path, path.Join("pkg", "concurrent_"+string(rune('0'+i))+".go"), "package pkg\n")
			c.InvalidateRoot(root.Path, "pkg")
			time.Sleep(5 * time.Millisecond)
		}
	}()
	wg.Wait()
}
