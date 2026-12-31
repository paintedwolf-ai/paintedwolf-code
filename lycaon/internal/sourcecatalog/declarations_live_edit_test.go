package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

type countingDeclExtractor struct {
	mu     sync.Mutex
	counts map[string]int
}

func (e *countingDeclExtractor) ParserVersion() string                         { return "live-edit-v1" }
func (e *countingDeclExtractor) Provides(context.Context, string, []byte) bool { return true }

func (e *countingDeclExtractor) ExtractDeclarations(_ context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.mu.Lock()
	if e.counts == nil {
		e.counts = make(map[string]int)
	}
	e.counts[relPath]++
	e.mu.Unlock()

	var decls []declindex.ExtractedDeclaration
	for idx, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "DECL" {
			decls = append(decls, declindex.ExtractedDeclaration{
				Name: fields[2],
				Kind: fields[1],
				Line: idx + 1,
			})
		}
	}
	return declindex.DeclarationExtraction{Supported: true, Declarations: decls}
}

func (e *countingDeclExtractor) count(relPath string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.counts[relPath]
}

func writeInPlace(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	testutil.FailErr(t, "open in-place "+path, err)
	_, err = f.WriteString(body)
	closeErr := f.Close()
	testutil.FailErr(t, "write in-place "+path, err)
	testutil.FailErr(t, "close in-place "+path, closeErr)
}

func sortedDeclarationNames(res declindex.DeclarationResult) []string {
	names := make([]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		names = append(names, row.Name)
	}
	slices.Sort(names)
	return names
}

func queryDeclarationNames(t *testing.T, c *Catalog, root Root, scope FileScope, ext *countingDeclExtractor) []string {
	t.Helper()
	res, err := c.Trees.EnumerateDeclarations(t.Context(), DeclarationQuery{
		ProjectID: "proj",
		Root:      root,
		Scope:     scope,
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate declarations", err)
	return sortedDeclarationNames(res)
}

func settleRoot(t *testing.T, desc, rootDir string) {
	t.Helper()
	wantSettle := repochange.SettleUnproven
	if repochange.PlatformBarrierOrdered {
		wantSettle = repochange.SettleQuiet
	}
	if st := repochange.SettleRootStatus(t.Context(), rootDir, time.Hour); st != wantSettle {
		t.Fatalf("%s: settle root = %v, want %v (ordered=%v)", desc, st, wantSettle, repochange.PlatformBarrierOrdered)
	}
}

func waitDeclarationNames(t *testing.T, desc string, c *Catalog, root Root, scope FileScope, ext *countingDeclExtractor, want ...string) {
	t.Helper()
	slices.Sort(want)
	testutil.WaitFor(t, desc, func() bool {
		res, err := c.Trees.EnumerateDeclarations(t.Context(), DeclarationQuery{
			ProjectID: "proj",
			Root:      root,
			Scope:     scope,
			Extractor: ext,
		})
		if errors.Is(err, pagedview.ErrExpired) {
			return false
		}
		testutil.FailErr(t, "enumerate declarations", err)
		return slices.Equal(sortedDeclarationNames(res), want)
	})
}

// TestLiveWatcherRefreshesDeclarationsAcrossEditModes exercises the real watcher
// and verifies that declaration search reflects in-place edits (same size and
// changed size), renames over a file, agent-tool edits, and edits during a
// listing, while an unchanged file is never parsed again.
func TestLiveWatcherRefreshesDeclarationsAcrossEditModes(t *testing.T) {
	rootDir := t.TempDir()
	root := Root{ID: "root", Path: rootDir}
	targetPath := filepath.Join(rootDir, "target.go")
	unchangedPath := filepath.Join(rootDir, "unchanged.go")

	testutil.FailErr(t, "seed target", os.WriteFile(targetPath, []byte("DECL function AlphaOne\n"), 0o600))
	testutil.FailErr(t, "seed unchanged", os.WriteFile(unchangedPath, []byte("DECL function SteadySym\n"), 0o600))

	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	t.Cleanup(catalog.follow())
	repochangetest.Watch(t, rootDir)
	if !repochange.Coverage(rootDir).Watching {
		t.Fatal("live source watcher did not start")
	}

	// Ensure the structural index is clean so EnumerateDeclarations exercises
	// the clean-index discovery path.
	testutil.WaitFor(t, "clean structural index", func() bool {
		idx, _, err := catalog.Trees.OpenIndex(t.Context(), "proj", root, 2*time.Second)
		if err != nil || idx == nil {
			return false
		}
		p, frontier, pErr := idx.ValidateScopeCoverage(t.Context(), ".")
		_ = idx.Close()
		return pErr == nil && p.Clean() && len(frontier) == 0
	})

	ext := &countingDeclExtractor{}
	queryNames := func(scope FileScope) []string {
		t.Helper()
		return queryDeclarationNames(t, catalog, root, scope, ext)
	}
	waitNames := func(desc string, want ...string) {
		t.Helper()
		waitDeclarationNames(t, desc, catalog, root, FileScope{}, ext, want...)
	}

	// Initial warm search parses both files once.
	if got := queryNames(FileScope{}); !slices.Equal(got, []string{"AlphaOne", "SteadySym"}) {
		t.Fatalf("initial symbols = %v, want [AlphaOne SteadySym]", got)
	}
	if ext.count("target.go") != 1 || ext.count("unchanged.go") != 1 {
		t.Fatalf("initial parse counts = target:%d unchanged:%d, want 1, 1", ext.count("target.go"), ext.count("unchanged.go"))
	}

	// 1. Edit in place keeping byte size unchanged ("AlphaOne" -> "BravoTwo", both 8 bytes).
	writeInPlace(t, targetPath, "DECL function BravoTwo\n")
	settleRoot(t, "after same-size in-place edit", rootDir)
	waitNames("in-place edit renaming symbol with unchanged size", "BravoTwo", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after same-size in-place edit, want 1", ext.count("unchanged.go"))
	}

	// 1b. Edit in place adding a new symbol and then removing a symbol.
	writeInPlace(t, targetPath, "DECL function BravoTwo\nDECL function AddedNine\n")
	settleRoot(t, "after add-symbol in-place edit", rootDir)
	waitNames("in-place edit adding new symbol", "AddedNine", "BravoTwo", "SteadySym")
	writeInPlace(t, targetPath, "DECL function BravoTwo\n")
	settleRoot(t, "after remove-symbol in-place edit", rootDir)
	waitNames("in-place edit removing symbol", "BravoTwo", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after add/remove in-place edits, want 1", ext.count("unchanged.go"))
	}

	// 2. Edit in place changing byte size.
	writeInPlace(t, targetPath, "DECL function CharlieThreeLongerName\n")
	settleRoot(t, "after size-changing in-place edit", rootDir)
	waitNames("in-place edit with changed size", "CharlieThreeLongerName", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after size-changing in-place edit, want 1", ext.count("unchanged.go"))
	}
	// A subsequent query with a different scope (bypassing matchesCoverage) must
	// not re-parse either file even though the structural index kept old size/mtime.
	targetAfterSizeEdit := ext.count("target.go")
	if got := queryNames(FileScope{IncludeHidden: true}); !slices.Equal(got, []string{"CharlieThreeLongerName", "SteadySym"}) {
		t.Fatalf("different-scope symbols = %v", got)
	}
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("scope change re-parsed unchanged.go: unchanged=%d (want 1)", ext.count("unchanged.go"))
	}
	if repochange.PlatformBarrierOrdered && ext.count("target.go") != targetAfterSizeEdit {
		t.Fatalf("scope change re-parsed target.go: target=%d (want %d, ordered=true)", ext.count("target.go"), targetAfterSizeEdit)
	}

	// 3. Rename over the file.
	tmpFile := filepath.Join(t.TempDir(), "replacement.go")
	testutil.FailErr(t, "write replacement", os.WriteFile(tmpFile, []byte("DECL function DeltaFour\n"), 0o600))
	testutil.FailErr(t, "rename over target", os.Rename(tmpFile, targetPath))
	settleRoot(t, "after rename over target", rootDir)
	waitNames("rename over target", "DeltaFour", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after rename over target, want 1", ext.count("unchanged.go"))
	}

	// 4. Agent tool edit (writes file + SourceMutation notification).
	writeInPlace(t, targetPath, "DECL function EchoFive\n")
	repochange.NotifyWorktreeDebounced(t.Context(), rootDir, []string{"target.go"}, repochange.SourceMutation)
	settleRoot(t, "after agent tool edit", rootDir)
	waitNames("agent tool edit", "EchoFive", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after agent tool edit, want 1", ext.count("unchanged.go"))
	}

	// 5. Edit in place during a catalog listing.
	origBuild := catalog.build
	inListing, releaseListing := make(chan struct{}), make(chan struct{})
	var pauseOnce sync.Once
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		snap, err := origBuild(ctx, roots, policy)
		pauseOnce.Do(func() {
			close(inListing)
			<-releaseListing
		})
		return snap, err
	}
	listDone := make(chan error, 1)
	go func() {
		_, _, err := catalog.ObserveWithin(t.Context(), "proj-listing", []Root{root}, time.Minute)
		listDone <- err
	}()
	<-inListing
	writeInPlace(t, targetPath, "DECL function FoxtrotSix\n")
	close(releaseListing)
	testutil.FailErr(t, "finish listing", <-listDone)
	catalog.build = origBuild

	settleRoot(t, "after edit during listing", rootDir)
	waitNames("edit in place during listing", "FoxtrotSix", "SteadySym")
	if ext.count("unchanged.go") != 1 {
		t.Fatalf("unchanged.go parsed %d times after edit during listing, want 1", ext.count("unchanged.go"))
	}
}

// Reopening a persisted declaration store without changes parses nothing, while
// an in-place edit with restored timestamps reported through the real watcher
// after restart still refreshes declarations.
func TestLiveWatcherRestartPreservesReuseAndHonorsNewInvalidation(t *testing.T) {
	rootDir := t.TempDir()
	treeDir := t.TempDir()
	root := Root{ID: "root", Path: rootDir}
	targetPath := filepath.Join(rootDir, "target.go")
	unchangedPath := filepath.Join(rootDir, "unchanged.go")

	testutil.FailErr(t, "seed target", os.WriteFile(targetPath, []byte("DECL function AlphaOne\n"), 0o600))
	testutil.FailErr(t, "seed unchanged", os.WriteFile(unchangedPath, []byte("DECL function SteadySym\n"), 0o600))

	repochangetest.Watch(t, rootDir)
	if !repochange.Coverage(rootDir).Watching {
		t.Fatal("live source watcher did not start")
	}

	// First process: load declarations and advance invalidation sequence.
	first := New()
	first.Trees.treeDir = treeDir
	stopFirst := first.follow()
	ext1 := &countingDeclExtractor{}
	if got := queryDeclarationNames(t, first, root, FileScope{}, ext1); !slices.Equal(got, []string{"AlphaOne", "SteadySym"}) {
		t.Fatalf("first process initial = %v", got)
	}
	writeInPlace(t, targetPath, "DECL function BravoTwo\n")
	// Flush the platform watcher and debouncer. On platforms with barrier
	// ordering, SettleQuiet proves no trailing event from the first edit can
	// arrive after the second process opens; elsewhere SettleUnproven allows a
	// late notice for target.go while unchanged.go remains untouched.
	settleRoot(t, "after first edit", rootDir)
	waitDeclarationNames(t, "first process edit", first, root, FileScope{}, ext1, "BravoTwo", "SteadySym")
	stopFirst()
	testutil.FailErr(t, "close first trees", first.Trees.Drain(t.Context()))

	// Second process: open without any change. When barrier order is proven,
	// nothing is parsed; otherwise a late notice for target.go may re-read it
	// while unchanged.go is never parsed and returned names stay accurate.
	second := New()
	second.Trees.treeDir = treeDir
	t.Cleanup(func() { testutil.FailErr(t, "drain second catalog", second.Drain(context.Background())) })
	t.Cleanup(second.follow())
	ext2 := &countingDeclExtractor{}
	if got := queryDeclarationNames(t, second, root, FileScope{}, ext2); !slices.Equal(got, []string{"BravoTwo", "SteadySym"}) {
		t.Fatalf("reopened symbols = %v, want [BravoTwo SteadySym]", got)
	}
	if ext2.count("unchanged.go") != 0 {
		t.Fatalf("reopen without change parsed unchanged.go %d times, want 0", ext2.count("unchanged.go"))
	}
	if repochange.PlatformBarrierOrdered && ext2.count("target.go") != 0 {
		t.Fatalf("reopen without change parsed target.go %d times, want 0 (ordered=true)", ext2.count("target.go"))
	}

	// Write in place with same byte length and restored mtime (renamed symbol),
	// then add a new symbol and remove a symbol, all through the real watcher.
	origInfo, err := os.Lstat(targetPath)
	testutil.FailErr(t, "lstat before restart edit", err)
	writeInPlace(t, targetPath, "DECL function DeltaSix\n")
	testutil.FailErr(t, "restore mtime", os.Chtimes(targetPath, origInfo.ModTime(), origInfo.ModTime()))
	settleRoot(t, "after restarted renamed symbol edit", rootDir)
	waitDeclarationNames(t, "restarted process renamed symbol in-place edit", second, root, FileScope{}, ext2, "DeltaSix", "SteadySym")
	writeInPlace(t, targetPath, "DECL function DeltaSix\nDECL function RestartNew\n")
	settleRoot(t, "after restarted add symbol edit", rootDir)
	waitDeclarationNames(t, "restarted process new symbol in-place edit", second, root, FileScope{}, ext2, "DeltaSix", "RestartNew", "SteadySym")
	writeInPlace(t, targetPath, "DECL function RestartNew\n")
	settleRoot(t, "after restarted remove symbol edit", rootDir)
	waitDeclarationNames(t, "restarted process removed symbol in-place edit", second, root, FileScope{}, ext2, "RestartNew", "SteadySym")
	if ext2.count("unchanged.go") != 0 {
		t.Fatalf("unchanged.go parsed %d times after restart edits, want 0", ext2.count("unchanged.go"))
	}
}
