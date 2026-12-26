package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A project whose root resolution and drive accesses block must not hold
// TreeStores.mu or stall another project from opening, searching, or receiving
// change deliveries — including when a delivery arrives FOR the stuck project.
func TestBlockedRootResolutionAndDeliveryDoNotStallOtherProjects(t *testing.T) {
	catalog, healthy := indexFixture(t)
	writeIndexFile(t, healthy.Path, "a.txt", "alpha")

	stuckDir := t.TempDir()
	stuckRoot := Root{ID: "stuck", Path: stuckDir}
	writeIndexFile(t, stuckDir, "stuck.txt", "before")
	stuckClean := cleanAbs(stuckDir)

	// First open the stuck store while the drive still answers so it sits in
	// c.trees and receives deliveries.
	_ = waitIndex(t, catalog, stuckRoot)
	stuckPhys, err := filepath.EvalSymlinks(stuckDir)
	testutil.FailErr(t, "eval stuckDir", err)
	stuckPhys = filepath.Clean(stuckPhys)

	// Now simulate the stuck drive becoming unresponsive on EVERY file access
	// (resolution, volumes, and walks).
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	blockIfStuck := func(path string) {
		if cleanAbs(path) == stuckClean {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		blockIfStuck(path)
		return filepath.EvalSymlinks(path)
	}
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		blockIfStuck(dir)
		return fspath.NewVolumes([]string{"/", stuckClean}, dir)
	}
	origBuild := catalog.build
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		for _, r := range roots {
			blockIfStuck(r.Path)
		}
		return origBuild(ctx, roots, policy)
	}

	// Start a second open of a summary store on the stuck root that blocks in
	// resolveRoot outside TreeStores.mu.
	stuckOpenDone := make(chan error, 1)
	go func() {
		r, _, err := catalog.Trees.OpenSummary(t.Context(), "project-stuck", stuckRoot, TreeScope{Key: "summary"}, 0)
		if r != nil {
			_ = r.Close()
		}
		stuckOpenDone <- err
	}()
	<-entered

	// Deliver a change FOR the stuck root itself through the bus observer path:
	// synchronous delivery must not block on the stuck drive or hold TreeStores.mu
	// across file I/O.
	catalog.observeRepoChange(t.Context(), repochange.Event{
		ProjectDir:  stuckRoot.Path,
		PhysicalDir: stuckPhys,
		Kind:        repochange.WorktreeChanged,
		Paths:       []string{"stuck.txt"},
	})
	catalog.adoptEpoch(stuckPhys)

	// Meanwhile, project-healthy opens, searches, and receives its own changes.
	list, _, err := catalog.ObserveWithin(t.Context(), "project-healthy", []Root{healthy}, time.Minute)
	testutil.FailErr(t, "observe healthy project", err)
	if len(list.Entries) != 1 {
		t.Fatalf("healthy list = %+v, want 1 entry", list.Entries)
	}
	if paths := indexedPaths(t, waitIndex(t, catalog, healthy), FileScope{}); len(paths) != 1 {
		t.Fatalf("healthy index = %v, want 1 path", paths)
	}

	writeIndexFile(t, healthy.Path, "b.txt", "beta")
	catalog.InvalidateRootChange(healthy.Path, []string{"b.txt"}, repochange.StructuralPathSet{Paths: []string{"b.txt"}})
	catalog.Trees.adoptTreeEpoch(healthy.Path)

	if paths := indexedPaths(t, waitIndex(t, catalog, healthy), FileScope{}); len(paths) != 2 {
		t.Fatalf("healthy index after delivery = %v, want 2 paths", paths)
	}

	unlock()
	testutil.FailErr(t, "finish unblocked stuck summary open", <-stuckOpenDone)
}

// CurrentSettled must return immediately without touching a stuck drive
// (neither symlink resolution, volume discovery, nor walk); physical-place
// resolution belongs to the background build it starts.
func TestCurrentSettledDoesNotWaitForBlockedRootResolution(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	stuckDir := t.TempDir()
	stuckRoot := Root{ID: "stuck", Path: stuckDir}
	writeIndexFile(t, stuckDir, "one.txt", "1")
	stuckClean := cleanAbs(stuckDir)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	blockIfStuck := func(path string) {
		if cleanAbs(path) == stuckClean {
			<-release
		}
	}
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		blockIfStuck(path)
		return filepath.EvalSymlinks(path)
	}
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		blockIfStuck(dir)
		return fspath.NewVolumes([]string{"/", stuckClean}, dir)
	}
	origBuild := catalog.build
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		for _, r := range roots {
			blockIfStuck(r.Path)
		}
		return origBuild(ctx, roots, policy)
	}

	// Call CurrentSettled synchronously while every drive access to stuckDir is
	// blocked on release. It must return immediately without touching the drive.
	_, settled := catalog.CurrentSettled(t.Context(), "p-stuck", []Root{stuckRoot})
	if settled {
		t.Fatal("cold CurrentSettled reported settled while build is blocked")
	}
	unlock()

	// Warm the root while the drive answers, then block every drive access again:
	// CurrentSettled must still return immediately using the known physical keys.
	_, _, err := catalog.ObserveWithin(t.Context(), "p-stuck", []Root{stuckRoot}, time.Minute)
	testutil.FailErr(t, "warm stuck root", err)

	release2 := make(chan struct{})
	var release2Once sync.Once
	unlock2 := func() { release2Once.Do(func() { close(release2) }) }
	t.Cleanup(unlock2)
	blockAgain := func(path string) {
		if cleanAbs(path) == stuckClean {
			<-release2
		}
	}
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		blockAgain(path)
		return filepath.EvalSymlinks(path)
	}
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		blockAgain(dir)
		return fspath.NewVolumes([]string{"/", stuckClean}, dir)
	}
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		for _, r := range roots {
			blockAgain(r.Path)
		}
		return origBuild(ctx, roots, policy)
	}
	if _, settled := catalog.CurrentSettled(t.Context(), "p-stuck", []Root{stuckRoot}); !settled {
		t.Fatal("warm CurrentSettled did not report settled using known physical keys")
	}
	unlock2()
}

// A failed EvalSymlinks leaves the root's physical place unknown rather than
// caching the unresolved lexical path, so a drive that recovers is resolved on
// the next refresh and deliveries under the real path match.
func TestFailedRootResolutionStaysUnknownAndRetries(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o755))
	writeIndexFile(t, realDir, "one.txt", "1")
	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink real", os.Symlink(realDir, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	var failResolve atomic.Bool
	failResolve.Store(true)
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		if failResolve.Load() {
			return "", errors.New("drive temporarily unavailable")
		}
		return filepath.EvalSymlinks(path)
	}

	_, err := catalog.Trees.indexStore(t.Context(), "p", linkRoot)
	testutil.FailErr(t, "open store while resolve fails", err)
	if initialPhys := catalog.Trees.places.known(linkRoot.Path); initialPhys != "" {
		t.Fatalf("failed resolve cached physical place = %q, want empty (unknown)", initialPhys)
	}

	// Once the drive answers, the store's refresh retries and learns the real path.
	failResolve.Store(false)
	_ = waitIndex(t, catalog, linkRoot)
	realCanon, err := filepath.EvalSymlinks(realDir)
	testutil.FailErr(t, "eval realDir", err)
	if learnedPhys := catalog.Trees.places.known(linkRoot.Path); string(learnedPhys) != filepath.Clean(realCanon) {
		t.Fatalf("retried physical place = %q, want %q", learnedPhys, filepath.Clean(realCanon))
	}
}

// Through the real repochange bus, a root attached via a symlink matches
// changes reported under that link, under the real path, and under a second
// symlink without resolving symlinks inside delivery; the catalog list settles
// afterward; and repointing the symlink while the store is open updates the
// store's physical place and runs a full pass.
func TestBusDeliveryMatchesSymlinkedRootAcrossAliasesAndRepoint(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	realA := filepath.Join(base, "real-a")
	realB := filepath.Join(base, "real-b")
	testutil.FailErr(t, "mkdir real-a", os.MkdirAll(realA, 0o755))
	testutil.FailErr(t, "mkdir real-b", os.MkdirAll(realB, 0o755))
	writeIndexFile(t, realA, "first.txt", "one")
	writeIndexFile(t, realB, "second.txt", "two")

	link1 := filepath.Join(base, "link-1")
	link2 := filepath.Join(base, "link-2")
	testutil.FailErr(t, "symlink link1 -> real-a", os.Symlink(realA, link1))
	testutil.FailErr(t, "symlink link2 -> real-a", os.Symlink(realA, link2))
	linkRoot := Root{ID: "link", Path: link1}

	var resolveCalls atomic.Int32
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		resolveCalls.Add(1)
		return filepath.EvalSymlinks(path)
	}

	// Initial index and catalog list warm up under link1.
	if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != 1 {
		t.Fatalf("initial index = %v, want 1 path", paths)
	}
	list, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "initial catalog observe", err)
	if len(list.Entries) != 1 || !settled {
		t.Fatalf("initial catalog entries = %d settled = %v, want 1 settled", len(list.Entries), settled)
	}
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot}); settled {
		t.Fatal("CurrentSettled claimed settled for a root behind an unwatched symlink")
	}
	// Wait for the async link check started by CurrentSettled so it does not
	// race with the resolveCalls counter during bus delivery checks below.
	testutil.WaitFor(t, "CurrentSettled link check finishes", func() bool {
		catalog.Trees.places.mu.RLock()
		idle := len(catalog.Trees.places.checking) == 0
		catalog.Trees.places.mu.RUnlock()
		return idle
	})
	if resolveCalls.Load() == 0 {
		t.Fatal("expected symlink resolution during root open")
	}

	// Report changes through the real bus under link1, realA, and link2.
	for i, tc := range []struct {
		reportDir string
		file      string
		wantCount int
	}{
		{link1, "from-link1.txt", 2},
		{realA, "from-real.txt", 3},
		{link2, "from-link2.txt", 4},
	} {
		writeIndexFile(t, realA, tc.file, "v")
		callsBefore := resolveCalls.Load()
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: tc.reportDir,
			Kind:       repochange.WorktreeChanged,
			Paths:      []string{tc.file},
		})
		if got := resolveCalls.Load(); got != callsBefore {
			t.Fatalf("case %d (%s): bus delivery invoked resolveRoot %d times, want 0", i, tc.file, got-callsBefore)
		}
		if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != tc.wantCount {
			t.Fatalf("case %d (%s): index = %v, want %d paths", i, tc.file, paths, tc.wantCount)
		}
		list, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
		testutil.FailErr(t, "observe after "+tc.file, err)
		if len(list.Entries) != tc.wantCount || !settled {
			t.Fatalf("case %d (%s): catalog entries = %d settled = %v, want %d settled", i, tc.file, len(list.Entries), settled, tc.wantCount)
		}
	}

	// Repoint link1 -> realB while the store and file list stay open (without ReleaseTreeRoot).
	testutil.FailErr(t, "remove old symlink", os.Remove(link1))
	testutil.FailErr(t, "symlink link1 -> real-b", os.Symlink(realB, link1))

	// A bus event whose reported name is link1 but whose real place is now realB
	// proves the symlink moved and invalidates both the tree store and file list.
	writeIndexFile(t, realB, "third.txt", "three")
	callsBefore := resolveCalls.Load()
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: link1,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"third.txt"},
	})
	if got := resolveCalls.Load(); got != callsBefore {
		t.Fatalf("repoint bus delivery invoked resolveRoot %d times, want 0", got-callsBefore)
	}
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot}); settled {
		t.Fatal("catalog list stayed settled on old folder after symlink repoint")
	}

	paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{})
	if len(paths) != 2 || paths[0] != "second.txt" || paths[1] != "third.txt" {
		t.Fatalf("index after repointing open store = %v, want [second.txt third.txt]", paths)
	}
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "observe after repoint", err)
	if len(list.Entries) != 2 || !settled {
		t.Fatalf("catalog entries after repoint = %d settled = %v, want 2 settled", len(list.Entries), settled)
	}
	realBCanon, err := filepath.EvalSymlinks(realB)
	testutil.FailErr(t, "eval realB", err)
	if renewedPhys := catalog.Trees.places.known(linkRoot.Path); string(renewedPhys) != filepath.Clean(realBCanon) {
		t.Fatalf("renewed physical place = %q, want %q", renewedPhys, filepath.Clean(realBCanon))
	}

	// A subsequent change reported under realB reaches both the index and the file list.
	writeIndexFile(t, realB, "fourth.txt", "four")
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: realB,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"fourth.txt"},
	})
	paths = indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{})
	if len(paths) != 3 {
		t.Fatalf("index after change in new folder = %v, want 3 paths", paths)
	}
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "observe after change in new folder", err)
	if len(list.Entries) != 3 || !settled {
		t.Fatalf("catalog entries after change in new folder = %d settled = %v, want 3 settled", len(list.Entries), settled)
	}
}

// Repointing a symlinked root without any bus change must not leave CurrentSettled
// or ObserveWithin serving the old folder as settled — both directly and when an
// index query runs in between.
func TestSilentSymlinkRepointNoticedWithoutBusEvent(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	realA := filepath.Join(base, "real-a")
	realB := filepath.Join(base, "real-b")
	realC := filepath.Join(base, "real-c")
	for _, dir := range []string{realA, realB, realC} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}
	writeIndexFile(t, realA, "a.txt", "a")
	writeIndexFile(t, realB, "b.txt", "b")
	writeIndexFile(t, realC, "c.txt", "c")

	// Watch the target directories so their epochs stay unchanged and coverage is complete.
	repochangetest.Acquire(t)
	repochangetest.Watch(t, realA)
	repochangetest.Watch(t, realB)
	repochangetest.Watch(t, realC)

	link := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink link -> real-a", os.Symlink(realA, link))
	linkRoot := Root{ID: "link", Path: link}

	list, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "initial observe", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "a.txt" {
		t.Fatalf("initial observe = %v settled=%v, want [a.txt] settled", list.Entries, settled)
	}

	// 1. Repoint link -> realB, report nothing on the bus, and ask both CurrentSettled and ObserveWithin.
	testutil.FailErr(t, "remove link -> real-a", os.Remove(link))
	testutil.FailErr(t, "symlink link -> real-b", os.Symlink(realB, link))

	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot}); settled {
		t.Fatal("CurrentSettled returned settled on old folder after silent symlink repoint")
	}
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "observe after silent repoint to real-b", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "b.txt" {
		t.Fatalf("observe after silent repoint to real-b = %v settled=%v, want [b.txt] settled", list.Entries, settled)
	}

	// 2. Repoint link -> realC, report nothing on the bus, run an index query in between,
	// then ask both CurrentSettled and ObserveWithin.
	testutil.FailErr(t, "remove link -> real-b", os.Remove(link))
	testutil.FailErr(t, "symlink link -> real-c", os.Symlink(realC, link))

	if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != 1 || paths[0] != "c.txt" {
		t.Fatalf("index after silent repoint to real-c = %v, want [c.txt]", paths)
	}
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot}); settled {
		t.Fatal("CurrentSettled returned settled on old folder after silent repoint with index query")
	}
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "observe after silent repoint to real-c", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "c.txt" {
		t.Fatalf("observe after silent repoint to real-c = %v settled=%v, want [c.txt] settled", list.Entries, settled)
	}
}

// For a symlinked root without complete watcher coverage, asking only
// CurrentSettled still schedules reconciliation after the incomplete-coverage
// TTL elapses so the next build picks up a changed file. Also verifies that
// repeated CurrentSettled and ObserveWithin calls against a hung drive share
// one running check per folder.
func TestCurrentSettledReconcilesSymlinkedRootWithoutCompleteCoverage(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	catalog.now = func() time.Time { return now }

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o755))
	writeIndexFile(t, realDir, "one.txt", "1")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink link -> real", os.Symlink(realDir, link))
	linkRoot := Root{ID: "link", Path: link}

	// Warm initial snapshot without any watcher (incomplete coverage).
	first, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "initial observe", err)
	if !settled || len(first.Entries) != 1 {
		t.Fatalf("initial observe = %d entries settled=%v, want 1 settled", len(first.Entries), settled)
	}

	// Write a new file, advance past incompleteCoverageTTL, and ask ONLY CurrentSettled.
	writeIndexFile(t, realDir, "two.txt", "2")
	now = now.Add(incompleteCoverageTTL + time.Second)
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot}); settled {
		t.Fatal("CurrentSettled claimed settled on stale symlinked root without complete coverage")
	}

	// The next CurrentSettled starts the requested rebuild; wait for it to finish
	// and verify the new file is present.
	testutil.WaitFor(t, "rebuild picks up two.txt via CurrentSettled", func() bool {
		snap, _ := catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot})
		return len(snap.Entries) == 2
	})

	// One running check per folder when the drive hangs: multiple CurrentSettled
	// and timed-out ObserveWithin calls invoke resolveRoot only once.
	var calls atomic.Int32
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	hungDir := filepath.Join(base, "hung")
	testutil.FailErr(t, "mkdir hung", os.MkdirAll(hungDir, 0o755))
	hungRoot := Root{ID: "hung", Path: hungDir}
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		if cleanAbs(path) == cleanAbs(hungDir) {
			calls.Add(1)
			<-block
			return cleanAbs(hungDir), nil
		}
		return filepath.EvalSymlinks(path)
	}
	onMoved := func(rootPath string, oldPhys, newPhys PhysicalDir) {
		notifyTreePlaceMoved(catalog.Trees, rootPath, oldPhys, newPhys)
	}
	catalog.Trees.places.startCheck(hungRoot, catalog.Trees.resolvePhysicalDir, onMoved)
	catalog.Trees.places.startCheck(hungRoot, catalog.Trees.resolvePhysicalDir, onMoved)
	shortCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if catalog.Trees.places.resolveWithin(shortCtx, []Root{hungRoot}, catalog.Trees.resolvePhysicalDir, onMoved) != placesFailed {
		t.Fatal("resolveWithin did not report placesFailed on hung drive")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("hung root resolve calls = %d, want 1 shared check", got)
	}
}

// ObserveWithin counts only a check that began after its question: if a prior
// check already read A and is held while the symlink repoints to B, ObserveWithin
// waits for the coalesced follower check (never returning A as settled). Also
// verifies that a check dropped by clear() records nothing when it finishes.
func TestObserveWithinDoesNotTrustCheckStartedBeforeRepoint(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "a.txt", "from-a")
	writeIndexFile(t, dirB, "b.txt", "from-b")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink link -> dirA", os.Symlink(dirA, link))
	linkRoot := Root{ID: "link", Path: link}

	// Warm initial snapshot pointing at dirA.
	first, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, time.Minute)
	testutil.FailErr(t, "initial observe", err)
	if !settled || len(first.Entries) != 1 || first.Entries[0].Path != "a.txt" {
		t.Fatalf("initial observe = %+v settled=%v, want [a.txt] settled", first.Entries, settled)
	}

	// Hold the first check AFTER it has already read dirA.
	var resolveCalls atomic.Int32
	firstReadDone := make(chan struct{})
	releaseFirst := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	})
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if cleanAbs(path) == cleanAbs(link) && resolveCalls.Add(1) == 1 {
			close(firstReadDone)
			<-releaseFirst
		}
		return resolved, nil
	}

	// CurrentSettled starts the first check; wait until it has read dirA and is held.
	_, _ = catalog.CurrentSettled(t.Context(), "p", []Root{linkRoot})
	<-firstReadDone

	// Repoint the symlink to dirB with no change event on the bus.
	testutil.FailErr(t, "remove old link", os.Remove(link))
	testutil.FailErr(t, "repoint link -> dirB", os.Symlink(dirB, link))

	type observeOutcome struct {
		snap    Snapshot
		settled bool
		err     error
	}
	outCh := make(chan observeOutcome, 1)
	go func() {
		snap, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, 5*time.Second)
		outCh <- observeOutcome{snap: snap, settled: settled, err: err}
	}()

	// Wait until ObserveWithin has queued its follower behind the running check.
	testutil.WaitFor(t, "ObserveWithin queued follower check", func() bool {
		catalog.Trees.places.mu.RLock()
		active := catalog.Trees.places.checking[cleanAbs(link)]
		hasNext := active != nil && active.next != nil
		catalog.Trees.places.mu.RUnlock()
		return hasNext
	})
	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("resolveCalls while first check is held = %d, want 1 (follower waits on same goroutine)", got)
	}

	// Release the held first check; ObserveWithin must see B or unsettled, never A as settled.
	close(releaseFirst)
	out := <-outCh
	testutil.FailErr(t, "ObserveWithin after repoint", out.err)
	if out.settled {
		if len(out.snap.Entries) != 1 || out.snap.Entries[0].Path != "b.txt" {
			t.Fatalf("ObserveWithin returned stale settled entries %+v, want [b.txt]", out.snap.Entries)
		}
	}

	// A check dropped by clear() must record nothing when it finishes.
	clearHold := make(chan struct{})
	clearStarted := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-clearHold:
		default:
			close(clearHold)
		}
	})
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if cleanAbs(path) == cleanAbs(link) {
			select {
			case <-clearStarted:
			default:
				close(clearStarted)
			}
			<-clearHold
		}
		return resolved, nil
	}
	ch := catalog.Trees.places.ensureCheck(link, false, catalog.Trees.resolvePhysicalDir, nil)
	<-clearStarted
	catalog.Trees.places.clear()
	close(clearHold)
	<-ch.done
	if got := catalog.Trees.places.known(link); got != "" {
		t.Fatalf("check dropped by clear() still recorded %q, want empty", got)
	}
}

// A running content build for a root opened through a symlink is invalidated
// when a change arrives through the bus under the root's real directory.
func TestInvalidateContentMatchesSymlinkedRootDuringBuild(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o755))
	writeIndexFile(t, realDir, "one.txt", "alpha")
	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink real", os.Symlink(realDir, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	_ = waitIndex(t, catalog, linkRoot)
	store, err := catalog.Trees.indexStore(t.Context(), "p", linkRoot)
	testutil.FailErr(t, "get symlink store", err)

	build := &contentBuild{done: make(chan struct{})}
	store.mu.Lock()
	if store.content == nil {
		store.content = make(map[string]*contentBuild)
	}
	store.content["in-flight"] = build
	store.mu.Unlock()
	t.Cleanup(func() {
		close(build.done)
		store.mu.Lock()
		delete(store.content, "in-flight")
		store.mu.Unlock()
	})

	writeIndexFile(t, realDir, "one.txt", "beta")
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: realDir,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"one.txt"},
	})

	store.mu.Lock()
	invalidated := build.invalidated
	store.mu.Unlock()
	if !invalidated {
		t.Fatal("running content build for symlinked root was not invalidated by bus change under real path")
	}
}

type blockingDeclExtractor struct {
	matchRel string
	entered  chan struct{}
	release  <-chan struct{}
}

func (e *blockingDeclExtractor) ParserVersion() string { return "test-v1" }

func (e *blockingDeclExtractor) ExtractDeclarations(_ context.Context, relPath string, _ []byte) declindex.DeclarationExtraction {
	if relPath == e.matchRel {
		select {
		case e.entered <- struct{}{}:
		default:
		}
		<-e.release
	}
	return declindex.DeclarationExtraction{Supported: true}
}

// Background declaration warming uses the same per-volume metadata accounting
// as the other walkers: when the walk enters a folder on another volume, it
// releases the project's own volume and holds the nested volume instead.
func TestDeclarationWarmSwitchesVolumeOnNestedMount(t *testing.T) {
	catalog, root := indexFixture(t)
	shareDir := filepath.Join(root.Path, "share")
	writeIndexFile(t, root.Path, "root.go", "package root\n")
	writeIndexFile(t, shareDir, "nested.go", "package share\n")

	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 1, PerVolume: true},
	})
	catalog.Trees.broker = broker
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		return fspath.NewVolumes([]string{"/", shareDir}, dir)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	ext := &blockingDeclExtractor{matchRel: "share/nested.go", entered: entered, release: release}
	catalog.Trees.WarmDeclarations(t.Context(), "p", root, FileScope{}, ext)

	<-entered

	free := func(volume string) bool {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rel, err := broker.Acquire(ctx, backgroundwork.Request{
			Volume:    volume,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
		})
		if err == nil {
			rel()
		}
		return err == nil
	}

	if !free("/") {
		t.Fatal("root volume '/' is still held while declindex is scanning nested mount")
	}
	if free(shareDir) {
		t.Fatal("nested volume is not held while declindex is scanning inside it")
	}

	unlock()
	testutil.FailErr(t, "drain declarations", catalog.Trees.drainDeclarations(t.Context()))
}

// Holding os.OpenRoot (not link resolution) in navigationResources.Acquire must
// not hold navigationResources.mu: Detach under TreeStores.mu and Drain finish
// immediately, another project opens and receives changes, and the late-opened
// root descriptor is closed and discarded.
func TestNavigationAcquireOpensOutsideLockDuringDetachAndDrain(t *testing.T) {
	catalog, healthy := indexFixture(t)
	stuckDir := t.TempDir()
	writeIndexFile(t, stuckDir, "stuck.txt", "held")
	stuck := Root{ID: "stuck", Path: stuckDir}
	cleanedStuck := filepath.Clean(stuckDir)

	var openCalls atomic.Int32
	openEntered := make(chan struct{}, 4)
	var gateMu sync.Mutex
	openRelease := make(chan struct{})
	releaseCurrent := func() {
		gateMu.Lock()
		ch := openRelease
		openRelease = make(chan struct{})
		gateMu.Unlock()
		close(ch)
	}
	t.Cleanup(func() {
		gateMu.Lock()
		ch := openRelease
		gateMu.Unlock()
		select {
		case <-ch:
		default:
			close(ch)
		}
	})

	catalog.Trees.openRoot = func(path string) (*os.Root, error) {
		if filepath.Clean(path) == cleanedStuck {
			openCalls.Add(1)
			gateMu.Lock()
			ch := openRelease
			gateMu.Unlock()
			select {
			case openEntered <- struct{}{}:
			default:
			}
			<-ch
		}
		return os.OpenRoot(path)
	}

	stuckStore, err := catalog.Trees.indexStore(t.Context(), "p-stuck", stuck)
	testutil.FailErr(t, "admit stuck store", err)

	// Start first Acquire (blocks inside openRoot) and a second waiter whose own
	// context expires immediately without starting a second open.
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		_, rel, acqErr := stuckStore.navigation.Acquire(firstCtx, stuck.Path)
		if rel != nil {
			rel()
		}
		firstDone <- acqErr
	}()
	<-openEntered
	stuckStore.navigation.mu.Lock()
	firstOpen := stuckStore.navigation.opening
	stuckStore.navigation.mu.Unlock()
	if firstOpen == nil {
		t.Fatal("expected in-flight navOpenCall after entering openRoot")
	}

	shortCtx, cancelShort := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelShort()
	if _, _, acqErr := stuckStore.navigation.Acquire(shortCtx, stuck.Path); !errors.Is(acqErr, context.DeadlineExceeded) {
		t.Fatalf("second waiter err = %v, want DeadlineExceeded", acqErr)
	}
	if got := openCalls.Load(); got != 1 {
		t.Fatalf("stuck openRoot calls = %d, want 1 shared in-flight open", got)
	}

	// While stuck's openRoot is still blocked, Detach under TreeStores.mu and
	// healthy project open + change delivery must proceed without stalling.
	detachDone := make(chan struct{})
	go func() {
		catalog.Trees.onTreePlaceMoved(stuck.Path, PhysicalDir(cleanedStuck), PhysicalDir(cleanedStuck+"-moved"))
		close(detachDone)
	}()
	select {
	case <-detachDone:
	case <-time.After(2 * time.Second):
		t.Fatal("onTreePlaceMoved/Detach stalled while navigationResources.Acquire was opening folder")
	}

	writeIndexFile(t, healthy.Path, "fresh.txt", "ok")
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: healthy.Path,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"fresh.txt"},
	})
	healthySnap, _, err := catalog.ObserveWithin(t.Context(), "p-healthy", []Root{healthy}, 5*time.Second)
	testutil.FailErr(t, "healthy ObserveWithin while stuck open held", err)
	hasFresh := false
	for _, entry := range healthySnap.Entries {
		if entry.Path == "fresh.txt" {
			hasFresh = true
			break
		}
	}
	if !hasFresh {
		t.Fatalf("healthy project missed change delivery while stuck open was held: %+v", healthySnap.Entries)
	}

	// Cancel the first waiter, release the detached open, wait for runOpen to
	// finish, and verify the late descriptor is discarded purely because Detach
	// ran in between.
	cancelFirst()
	<-firstDone
	releaseCurrent()
	select {
	case <-firstOpen.done:
	case <-time.After(2 * time.Second):
		t.Fatal("first runOpen did not finish after releaseCurrent")
	}
	stuckStore.navigation.mu.Lock()
	if stuckStore.navigation.root != nil || stuckStore.navigation.opening != nil {
		stuckStore.navigation.mu.Unlock()
		t.Fatal("late-opened root was installed after Detach")
	}
	stuckStore.navigation.mu.Unlock()

	// Now start a second blocked open and Drain while it is still held: Drain
	// must not block, must wake the waiter, and must discard the late open.
	drainDone := make(chan error, 1)
	go func() {
		_, rel, acqErr := stuckStore.navigation.Acquire(t.Context(), stuck.Path)
		if rel != nil {
			rel()
		}
		drainDone <- acqErr
	}()
	<-openEntered
	stuckStore.navigation.mu.Lock()
	secondOpen := stuckStore.navigation.opening
	stuckStore.navigation.mu.Unlock()
	if secondOpen == nil {
		t.Fatal("expected second in-flight navOpenCall after entering openRoot")
	}

	if idle := stuckStore.navigation.Drain(); idle != nil {
		t.Fatal("Drain returned non-nil idle channel with zero active users")
	}
	select {
	case acqErr := <-drainDone:
		if acqErr == nil {
			t.Fatal("Acquire succeeded after Drain, want draining error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire waiter did not wake on Drain")
	}

	releaseCurrent()
	select {
	case <-secondOpen.done:
	case <-time.After(2 * time.Second):
		t.Fatal("second runOpen did not finish after releaseCurrent")
	}
	stuckStore.navigation.mu.Lock()
	if stuckStore.navigation.root != nil || stuckStore.navigation.opening != nil {
		stuckStore.navigation.mu.Unlock()
		t.Fatal("late-opened root was not discarded after Drain")
	}
	stuckStore.navigation.mu.Unlock()
}

// ObserveWithin never reports a generation as settled when its physical-place
// check fails, even for a plain non-symlink folder whose place was already known.
func TestObserveWithinNonSymlinkFolderUnsettledOnFailedPlaceCheck(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	plainDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve plain temp dir", err)
	writeIndexFile(t, plainDir, "alpha.txt", "one")
	plainRoot := Root{ID: "plain", Path: plainDir}

	var failCheck atomic.Bool
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		if failCheck.Load() {
			return "", errors.New("volume temporarily unreachable")
		}
		return filepath.EvalSymlinks(path)
	}

	// Initial call proves the non-symlink folder's place and settles.
	list, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{plainRoot}, 5*time.Second)
	testutil.FailErr(t, "initial ObserveWithin", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "alpha.txt" {
		t.Fatalf("initial settled=%v entries=%+v, want settled with alpha.txt", settled, list.Entries)
	}
	if catalog.Trees.places.needsLinkCheck(plainRoot) {
		t.Fatalf("expected plain non-symlink folder %q to have needsLinkCheck == false", plainDir)
	}

	// Next place check fails: ObserveWithin must NOT report settled.
	failCheck.Store(true)
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{plainRoot}, 5*time.Second)
	testutil.FailErr(t, "ObserveWithin during failed place check", err)
	if settled {
		t.Fatalf("ObserveWithin reported settled=true after failed place check on non-symlink folder (entries=%+v)", list.Entries)
	}

	// Once the place check succeeds again, ObserveWithin settles.
	failCheck.Store(false)
	list, settled, err = catalog.ObserveWithin(t.Context(), "p", []Root{plainRoot}, 5*time.Second)
	testutil.FailErr(t, "ObserveWithin after place check recovers", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "alpha.txt" {
		t.Fatalf("recovered settled=%v entries=%+v, want settled with alpha.txt", settled, list.Entries)
	}
}

// A second ObserveWithin arriving while the first reader's place check is still
// running onMoved must wait for the follower check rather than seeing the new
// physical directory before invalidation completes and serving the old folder's
// files as settled (even when both folders have equal epochs).
func TestObserveWithinWaitsForOnMovedBeforeSettling(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "from_a.txt", "a")
	writeIndexFile(t, dirB, "from_b.txt", "b")

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	list, settled, err := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "initial ObserveWithin on dirA", err)
	if !settled || len(list.Entries) != 1 || list.Entries[0].Path != "from_a.txt" {
		t.Fatalf("initial settled=%v entries=%+v, want settled from_a.txt", settled, list.Entries)
	}

	inOnMoved := make(chan struct{})
	releaseOnMoved := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unlockOnMoved := func() { releaseOnce.Do(func() { close(releaseOnMoved) }) }
	t.Cleanup(unlockOnMoved)

	prevOnMoved := catalog.Trees.onPlaceMoved
	catalog.Trees.onPlaceMoved = func(rootPath string, oldPhys, newPhys PhysicalDir) {
		enteredOnce.Do(func() { close(inOnMoved) })
		<-releaseOnMoved
		prevOnMoved(rootPath, oldPhys, newPhys)
	}

	// Repoint link -> dirB; dirA and dirB both have equal initial epochs.
	testutil.FailErr(t, "remove old link", os.Remove(linkPath))
	testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))

	type observeRes struct {
		list    Snapshot
		settled bool
		err     error
	}
	firstDone := make(chan observeRes, 1)
	go func() {
		l, s, e := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, 5*time.Second)
		firstDone <- observeRes{list: l, settled: s, err: e}
	}()

	select {
	case <-inOnMoved:
	case <-time.After(5 * time.Second):
		t.Fatal("first reader never entered onPlaceMoved")
	}

	// While reader 1 is held inside onPlaceMoved, reader 2 must NOT return
	// dirA's files as settled (it may return unsettled or already-rebuilt dirB).
	list2, settled2, err2 := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, 150*time.Millisecond)
	testutil.FailErr(t, "second ObserveWithin during onPlaceMoved", err2)
	if settled2 && (len(list2.Entries) != 1 || list2.Entries[0].Path != "from_b.txt") {
		t.Fatalf("second reader returned non-dirB files as settled while onMoved was still running: %+v", list2.Entries)
	}

	unlockOnMoved()
	res1 := <-firstDone
	testutil.FailErr(t, "first ObserveWithin after onMoved", res1.err)
	if !res1.settled || len(res1.list.Entries) != 1 || res1.list.Entries[0].Path != "from_b.txt" {
		t.Fatalf("first reader settled=%v entries=%+v, want settled from_b.txt", res1.settled, res1.list.Entries)
	}

	list3, settled3, err3 := catalog.ObserveWithin(t.Context(), "p", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "third ObserveWithin after onMoved", err3)
	if !settled3 || len(list3.Entries) != 1 || list3.Entries[0].Path != "from_b.txt" {
		t.Fatalf("third reader settled=%v entries=%+v, want settled from_b.txt", settled3, list3.Entries)
	}
}

// A move noticed by notePhysicalPlace (for example during a build in another
// project sharing the same symlink) must immediately prevent project 1's old
// generation from being reported as settled, even while onPlaceMoved is still
// blocked before invalidating project 1's record.
func TestNotePhysicalPlaceMovePreventsOldGenerationFromSettling(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "from_a.txt", "a")
	writeIndexFile(t, dirB, "from_b.txt", "b")

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	list1, settled1, err := catalog.ObserveWithin(t.Context(), "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "initial ObserveWithin on dirA for p1", err)
	if !settled1 || len(list1.Entries) != 1 || list1.Entries[0].Path != "from_a.txt" {
		t.Fatalf("initial p1 settled=%v entries=%+v, want settled from_a.txt", settled1, list1.Entries)
	}

	inOnMoved := make(chan struct{})
	releaseOnMoved := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unlockOnMoved := func() { releaseOnce.Do(func() { close(releaseOnMoved) }) }
	t.Cleanup(unlockOnMoved)

	prevOnMoved := catalog.Trees.onPlaceMoved
	catalog.Trees.onPlaceMoved = func(rootPath string, oldPhys, newPhys PhysicalDir) {
		enteredOnce.Do(func() { close(inOnMoved) })
		<-releaseOnMoved
		prevOnMoved(rootPath, oldPhys, newPhys)
	}

	// Repoint link -> dirB; dirA and dirB both have equal initial epochs.
	testutil.FailErr(t, "remove old link", os.Remove(linkPath))
	testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))

	// A build in a second project on the same link notices the move via
	// runRootBuild -> resolveAndNotePhysicalDir -> notePhysicalPlace.
	p2Done := make(chan error, 1)
	go func() {
		_, err := catalog.Snapshot(t.Context(), "p2", []Root{linkRoot})
		p2Done <- err
	}()

	select {
	case <-inOnMoved:
	case <-time.After(5 * time.Second):
		t.Fatal("p2 build never entered onPlaceMoved via notePhysicalPlace")
	}

	// While p2 is held inside onPlaceMoved (before p1's record is marked stale),
	// p1's ObserveWithin must NOT return dirA's files as settled.
	listAfter, settledAfter, errAfter := catalog.ObserveWithin(t.Context(), "p1", []Root{linkRoot}, 150*time.Millisecond)
	testutil.FailErr(t, "p1 ObserveWithin while notePhysicalPlace is blocked before marking", errAfter)
	if settledAfter && (len(listAfter.Entries) != 1 || listAfter.Entries[0].Path != "from_b.txt") {
		t.Fatalf("p1 returned old folder's files as settled while notePhysicalPlace was blocked before marking: %+v", listAfter.Entries)
	}

	unlockOnMoved()
	testutil.FailErr(t, "p2 Snapshot after release", <-p2Done)

	listFinal, settledFinal, errFinal := catalog.ObserveWithin(t.Context(), "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "p1 final ObserveWithin", errFinal)
	if !settledFinal || len(listFinal.Entries) != 1 || listFinal.Entries[0].Path != "from_b.txt" {
		t.Fatalf("p1 final settled=%v entries=%+v, want settled from_b.txt", settledFinal, listFinal.Entries)
	}
}

type stubDeclExtractor struct{}

func (stubDeclExtractor) ParserVersion() string { return "v1" }

func (stubDeclExtractor) Extract(_ context.Context, path string, _ []byte) ([]declindex.DeclarationEntry, bool, error) {
	return []declindex.DeclarationEntry{{Name: filepath.Base(path), Kind: "function", Line: 1}}, true, nil
}

// StoreFor must remain local-only: when resolveRoot blocks on an unresponsive
// drive, both Enumerate(WarmOnly) and Warm return immediately (cold and with an
// existing DB on disk), and never report covered before the place is known.
func TestDeclindexWarmOnlyAndWarmNeverBlockOnResolveRoot(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	dir := t.TempDir()
	writeIndexFile(t, dir, "a.go", "package a\nfunc Alpha() {}\n")
	root := Root{ID: "r1", Path: dir}
	declMgr := catalog.Trees.declarations()
	declMgr.SetExtractor(stubDeclExtractor{})

	blockResolve := make(chan struct{})
	var blockActive atomic.Bool
	blockActive.Store(true)
	var releaseOnce sync.Once
	releaseResolve := func() {
		releaseOnce.Do(func() {
			blockActive.Store(false)
			close(blockResolve)
		})
	}
	t.Cleanup(releaseResolve)

	catalog.Trees.resolveRoot = func(path string) (string, error) {
		if blockActive.Load() {
			<-blockResolve
		}
		return filepath.EvalSymlinks(path)
	}

	assertReturnsQuickly := func(label string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked on unresponsive resolveRoot", label)
		}
	}

	req := declindex.Query{
		ProjectID: "p1",
		RootID:    root.ID,
		RootPath:  root.Path,
		WarmOnly:  true,
		Extractor: stubDeclExtractor{},
	}

	// 1. Cold: WarmOnly and Warm return immediately while resolveRoot is blocked.
	assertReturnsQuickly("cold Enumerate(WarmOnly)", func() {
		res, err := declMgr.Enumerate(t.Context(), "p1:r1", req)
		testutil.FailErr(t, "cold WarmOnly Enumerate", err)
		if !res.Incomplete {
			t.Fatalf("cold WarmOnly Incomplete = false, want true: %+v", res)
		}
	})
	assertReturnsQuickly("cold Warm", func() {
		declMgr.Warm(t.Context(), "p1:r1", "p1", root.ID, root.Path, stubDeclExtractor{}, func(context.Context) {})
	})

	// 2. Warm DB on disk: populate with resolveRoot unblocked, then forget place
	// and block resolveRoot again. WarmOnly must still return immediately and
	// never report covered before the place is known.
	releaseResolve()
	warmReq := req
	warmReq.WarmOnly = false
	warmReq.WatchState = func(context.Context) declindex.WatchProof {
		return declindex.WatchProof{Valid: true, Epoch: 1}
	}
	res, err := declMgr.Enumerate(t.Context(), "p1:r1", warmReq)
	testutil.FailErr(t, "populate declaration DB", err)
	if res.Incomplete || len(res.Rows) == 0 {
		t.Fatalf("populate DB got incomplete=%v rows=%d, want complete non-empty", res.Incomplete, len(res.Rows))
	}

	catalog.Trees.places.forget(root.Path)
	blockResolve2 := make(chan struct{})
	var releaseOnce2 sync.Once
	releaseResolve2 := func() { releaseOnce2.Do(func() { close(blockResolve2) }) }
	t.Cleanup(releaseResolve2)
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		<-blockResolve2
		return filepath.EvalSymlinks(path)
	}

	warmOnlyReq := warmReq
	warmOnlyReq.WarmOnly = true
	assertReturnsQuickly("warm-DB Enumerate(WarmOnly) with unknown place", func() {
		res, err := declMgr.Enumerate(t.Context(), "p1:r1", warmOnlyReq)
		testutil.FailErr(t, "warm-DB WarmOnly Enumerate", err)
		if !res.Incomplete {
			t.Fatalf("warm-DB WarmOnly with unknown place returned covered (Incomplete=false): %+v", res)
		}
	})
	assertReturnsQuickly("warm-DB Warm with unknown place", func() {
		declMgr.Warm(t.Context(), "p1:r1", "p1", root.ID, root.Path, stubDeclExtractor{}, func(context.Context) {})
	})
}

// Subfolder eviction drops unused entries from rootPlaces.byRoot, and a place
// check that finishes after forget does not re-populate byRoot.
func TestRootPlacesEvictedWithSubfoldersAndForgetCancelsInFlightCheck(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	catalog.scopedLimit = 3
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	for i := range 6 {
		sub := filepath.Join(base, "sub-"+string(rune('a'+i)))
		testutil.FailErr(t, "mkdir subfolder", os.MkdirAll(sub, 0o755))
		writeIndexFile(t, sub, "f.txt", "x")
		_, err := catalog.Snapshot(t.Context(), "p1", []Root{{ID: "sub", Path: sub, BasePath: base}})
		testutil.FailErr(t, "snapshot subfolder", err)
	}

	catalog.Trees.places.mu.RLock()
	retained := len(catalog.Trees.places.byRoot)
	catalog.Trees.places.mu.RUnlock()
	// At most scopedLimit subfolders plus base watchRoot should remain.
	if retained > catalog.scopedLimit+1 {
		t.Fatalf("byRoot retained %d entries after 6 subfolders with scopedLimit=%d, want <= %d", retained, catalog.scopedLimit, catalog.scopedLimit+1)
	}

	// Start a check on a root, call forget while it is in flight, then let the
	// check finish; byRoot must remain empty for that root.
	ephemeral := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	ch := catalog.Trees.places.ensureCheck(ephemeral, true, func(path string) (PhysicalDir, bool) {
		startOnce.Do(func() { close(started) })
		<-release
		return PhysicalDir(path), true
	}, nil)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight check never started")
	}

	catalog.Trees.places.forget(ephemeral)
	releaseOnce.Do(func() { close(release) })

	select {
	case <-ch.done:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight check never finished")
	}

	if got := catalog.Trees.places.known(ephemeral); got != "" {
		t.Fatalf("byRoot re-populated with %q after forget invalidated in-flight check", got)
	}
}
