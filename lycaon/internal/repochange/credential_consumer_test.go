package repochange

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fakeNonrecursivePlatformWatcher struct {
	mu            sync.Mutex
	watched       map[string]struct{}
	watchedInodes map[string]os.FileInfo
	failOn        map[string]error
	onAdd         func(path string)
	pathAddCalls  int
	events        chan fsnotify.Event
	resync        chan struct{}
	errs          chan error
	closed        bool
}

func newFakeNonrecursivePlatformWatcher() *fakeNonrecursivePlatformWatcher {
	return &fakeNonrecursivePlatformWatcher{
		watched:       map[string]struct{}{},
		watchedInodes: map[string]os.FileInfo{},
		failOn:        map[string]error{},
		events:        make(chan fsnotify.Event, 64),
		resync:        make(chan struct{}, 8),
		errs:          make(chan error, 8),
	}
}

func (f *fakeNonrecursivePlatformWatcher) Add(path string) error {
	// Capture the inode at kernel-binding time (before onAdd runs) so tests can
	// simulate a directory replacement between backend binding and return.
	boundInfo, _ := os.Lstat(path)
	f.mu.Lock()
	f.pathAddCalls++
	hook := f.onAdd
	f.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("closed")
	}
	if err := f.failOn[path]; err != nil {
		return err
	}
	f.watched[path] = struct{}{}
	if boundInfo != nil {
		f.watchedInodes[path] = boundInfo
	}
	return nil
}

func (f *fakeNonrecursivePlatformWatcher) AddAnchored(path string, dir *os.File) (bool, error) {
	f.mu.Lock()
	hook := f.onAdd
	f.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	info, err := dir.Stat()
	if err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false, errors.New("closed")
	}
	if err := f.failOn[path]; err != nil {
		return false, err
	}
	prev, hadPrev := f.watchedInodes[path]
	replaced := hadPrev && prev != nil && !os.SameFile(prev, info)
	f.watched[path] = struct{}{}
	f.watchedInodes[path] = info
	return replaced, nil
}

func (f *fakeNonrecursivePlatformWatcher) Remove(path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.watched, path)
	delete(f.watchedInodes, path)
	return nil
}

func (f *fakeNonrecursivePlatformWatcher) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.events)
		close(f.resync)
		close(f.errs)
	}
	return nil
}

func (f *fakeNonrecursivePlatformWatcher) WatchList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.watched))
	for p := range f.watched {
		out = append(out, p)
	}
	return out
}

func (f *fakeNonrecursivePlatformWatcher) HasWatch(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.watched[path]
	return ok
}

func (f *fakeNonrecursivePlatformWatcher) EventChannel() <-chan fsnotify.Event { return f.events }
func (f *fakeNonrecursivePlatformWatcher) ResyncChannel() <-chan struct{}      { return f.resync }
func (f *fakeNonrecursivePlatformWatcher) ErrorChannel() <-chan error          { return f.errs }

func newNonrecursiveTestWatcher(t *testing.T, reg *watcherRegistry, root string) (*worktreeWatcher, *fakeNonrecursivePlatformWatcher) {
	t.Helper()
	cfg, err := sourcescope.DefaultConfig()
	testutil.FailErr(t, "default scope config", err)
	fw := newFakeNonrecursivePlatformWatcher()
	rootInfo, err := os.Stat(root)
	testutil.FailErr(t, "stat root", err)
	if reg.credConsumers == nil {
		reg.credConsumers = map[string]int{}
	}
	if reg.debounce == nil {
		reg.debounce = newDebouncer(DefaultDebounce)
	}
	if reg.credDebounce == nil {
		reg.credDebounce = newStreamDebouncer(DefaultDebounce, credentialDebounceStream)
	}
	reg.incarnationSeq++
	w := &worktreeWatcher{
		scope:       sourcescope.New(root, sourcescope.Options{Plane: cfg.Catalog}),
		root:        root,
		watcher:     fw,
		budget:      reg.budget,
		maxDirs:     reg.maxDirs,
		recursive:   false,
		done:        make(chan struct{}),
		watched:     map[string]int{},
		watchOwners: map[string]watchConsumers{},
		rootInfo:    rootInfo,
		incarnation: reg.incarnationSeq,
		debounce:    reg.debounce,
		cred:        credentialWatchState{debounce: reg.credDebounce},
		loopContext: t.Context(),
		syncCh:      make(chan chan SettleStatus),
	}
	if w.addDir(root, 1) != addRegistered {
		w.setTruncated(1)
	}
	reg.mu.Lock()
	reg.byDir[root] = w
	reg.mu.Unlock()
	t.Cleanup(func() { w.close() })
	return w, fw
}

func TestCredentialConsumerSharedWatchSurvivesMarkerChangeAndReleasesOnUnregister(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	nestedSub := filepath.Join(nested, "sub")
	testutil.FailErr(t, "mkdir nested/sub", os.MkdirAll(nestedSub, 0o755))

	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	w, fw := newNonrecursiveTestWatcher(t, reg, root)

	// Catalog seeds nested and nested/sub before .git marker exists.
	reg.SeedExisting(t.Context(), root, []WatchDirectory{
		{Path: root},
		{Path: nested},
		{Path: nestedSub},
	})
	if !reg.DirWatched(root, "nested") || !fw.HasWatch(nested) || !fw.HasWatch(nestedSub) {
		t.Fatal("catalog did not watch nested directories before marker creation")
	}

	// Register credential consumer and seed the same directories.
	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{
		{Path: root},
		{Path: nested},
		{Path: nestedSub},
	})

	// Create nested/.git marker while subscribed.
	gitMarker := filepath.Join(nested, ".git")
	testutil.FailErr(t, "write nested .git", os.WriteFile(gitMarker, []byte("gitdir: ../.git/worktrees/nested\n"), 0o600))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: gitMarker, Op: fsnotify.Create})

	// Catalog drops nested from DirWatched, but physical watches stay alive for credential consumer.
	if reg.DirWatched(root, "nested") {
		t.Fatal("catalog still reported nested checkout as catalog-watched")
	}
	if !fw.HasWatch(nested) || !fw.HasWatch(nestedSub) {
		t.Fatal("marker creation dropped shared physical watches still owned by credential consumer")
	}

	// Write inside nested/sub/.env routes ONLY to credential observer, not catalog epoch.
	var credMu sync.Mutex
	var credPaths []string
	stopCred := RegisterCredentialObserver(func(_ context.Context, ev Event) {
		if canonicalDir(ev.ProjectDir) == canonicalDir(root) {
			credMu.Lock()
			credPaths = append(credPaths, ev.Paths...)
			credMu.Unlock()
		}
	})
	defer stopCred()

	reg.debounce.FlushForTest(t.Context())
	sharedBefore := CurrentEpoch(root)
	credBefore := CurrentCredentialEpochByKey(PhysicalKey(root))

	envFile := filepath.Join(nestedSub, ".env")
	testutil.FailErr(t, "write nested env", os.WriteFile(envFile, []byte("TOKEN=synthetic-1111\n"), 0o600))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: envFile, Op: fsnotify.Write})

	// Credential epoch advances immediately at acceptance before debounce flush.
	if CredentialEpochCurrentByKey(PhysicalKey(root), credBefore) {
		t.Fatal("credential epoch did not advance on event acceptance before debounce")
	}
	if !EpochCurrent(root, sharedBefore) {
		t.Fatal("boundary credential write invalidated shared catalog epoch")
	}

	reg.credDebounce.FlushForTest(t.Context())
	credMu.Lock()
	gotPaths := append([]string(nil), credPaths...)
	credMu.Unlock()
	if !slices.Contains(gotPaths, "nested/sub/.env") {
		t.Fatalf("credential observer did not receive boundary path: %v", gotPaths)
	}

	// Unregister credential consumer: physical watches owned ONLY by credentials release.
	unreg()
	if fw.HasWatch(nested) || fw.HasWatch(nestedSub) {
		t.Fatal("credential-only physical watches leaked after last credential consumer unregistered")
	}
	if !fw.HasWatch(root) {
		t.Fatal("root catalog watch was wrongly removed when credential consumer unregistered")
	}
}

func TestCredentialConsumerNonrecursiveAdoptionAndRemoval(t *testing.T) {
	root := t.TempDir()
	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	w, fw := newNonrecursiveTestWatcher(t, reg, root)
	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	defer unreg()

	// Create curated boundary directory build/sub with an .env and a .git dir inside it.
	buildSub := filepath.Join(root, "build", "sub")
	buildGit := filepath.Join(root, "build", ".git")
	testutil.FailErr(t, "mkdir build/sub", os.MkdirAll(buildSub, 0o755))
	testutil.FailErr(t, "mkdir build/.git", os.MkdirAll(buildGit, 0o755))
	testutil.FailErr(t, "write build/sub/.env", os.WriteFile(filepath.Join(buildSub, ".env"), []byte("TOKEN=adopted-1111\n"), 0o600))

	// Create symlink inside build pointing outside root; must not be watched.
	outside := t.TempDir()
	testutil.FailErr(t, "symlink outside", os.Symlink(outside, filepath.Join(root, "build", "link")))

	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(root, "build"), Op: fsnotify.Create})
	if !fw.HasWatch(filepath.Join(root, "build")) || !fw.HasWatch(buildSub) {
		t.Fatal("credential adoption did not watch newly created boundary subtree")
	}
	if fw.HasWatch(buildGit) || fw.HasWatch(filepath.Join(root, "build", "link")) || fw.HasWatch(outside) {
		t.Fatal("credential adoption watched excluded .git or symlink path")
	}
	if reg.DirWatched(root, "build") {
		t.Fatal("catalog DirWatched reported boundary dir as watched")
	}

	// Remove build/sub and confirm watch is forgotten.
	testutil.FailErr(t, "remove build/sub", os.RemoveAll(buildSub))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: buildSub, Op: fsnotify.Remove})
	if fw.HasWatch(buildSub) {
		t.Fatal("removed credential subtree remained watched")
	}
}

func TestCredentialConsumerSharedCapExhaustionAcrossBatchesAndSecondRoot(t *testing.T) {
	// Exercise shared descriptors.MaxWatchDirectories budget (4,096 on base)
	// across batches and a second root.
	root1 := t.TempDir()
	root2 := t.TempDir()
	reg := newBudgetedRegistry(descriptors.MaxWatchDirectories)
	t.Cleanup(reg.CloseAll)
	_, fw1 := newNonrecursiveTestWatcher(t, reg, root1)
	_, _ = newNonrecursiveTestWatcher(t, reg, root2)
	u1 := reg.RegisterCredentialRoot(t.Context(), root1)
	defer u1()
	u2 := reg.RegisterCredentialRoot(t.Context(), root2)
	defer u2()

	// Seed root1 with 4,090 real directories in batches of 128; root1 + root2 already used 2.
	var batch []WatchDirectory
	for i := range 4090 {
		dir := filepath.Join(root1, fmt.Sprintf("d%04d", i))
		testutil.FailErr(t, "mkdir root1 dir", os.Mkdir(dir, 0o755))
		batch = append(batch, WatchDirectory{Path: dir})
		if len(batch) == 128 {
			reg.SeedCredential(t.Context(), root1, batch)
			batch = nil
		}
	}
	if len(batch) > 0 {
		reg.SeedCredential(t.Context(), root1, batch)
	}
	if cov1 := reg.CredentialCoverage(root1); !cov1.Complete || cov1.Truncated != 0 {
		t.Fatalf("root1 within shared 4096 cap should be complete: %+v", cov1)
	}

	// Root2 tries to seed 20 real directories; only 4 slots remain in the 4,096 shared budget.
	var r2Dirs []WatchDirectory
	for i := range 20 {
		dir := filepath.Join(root2, fmt.Sprintf("r2-%02d", i))
		testutil.FailErr(t, "mkdir root2 dir", os.Mkdir(dir, 0o755))
		r2Dirs = append(r2Dirs, WatchDirectory{Path: dir})
	}
	reg.SeedCredential(t.Context(), root2, r2Dirs)
	cov2 := reg.CredentialCoverage(root2)
	if cov2.Complete || !cov2.StableIncomplete || cov2.Truncated == 0 {
		t.Fatalf("root2 after exhausting shared %d cap = %+v, want StableIncomplete with Truncated > 0",
			descriptors.MaxWatchDirectories, cov2)
	}

	// Early registration failure in batch 1 followed by later success in batch 2
	// must NOT erase batch 1's shortfall.
	failDir := filepath.Join(root1, "fail-early")
	okDir := filepath.Join(root1, "ok-later")
	testutil.FailErr(t, "mkdir failDir", os.Mkdir(failDir, 0o755))
	testutil.FailErr(t, "mkdir okDir", os.Mkdir(okDir, 0o755))
	fw1.failOn[failDir] = errors.New("permission denied")
	reg.SeedCredential(t.Context(), root1, []WatchDirectory{{Path: failDir}})
	// Reuse an already watched path on root1 in batch 2.
	reg.SeedCredential(t.Context(), root1, []WatchDirectory{{Path: filepath.Join(root1, "d0000")}, {Path: okDir}})
	cov1After := reg.CredentialCoverage(root1)
	if cov1After.Complete || cov1After.Truncated == 0 {
		t.Fatalf("later successful batch erased earlier registration failure: %+v", cov1After)
	}
}

func TestCatalogPolicyUnwatchedDistinctAcrossPartialCredentialSeedsAndReplacement(t *testing.T) {
	root := t.TempDir()
	buildDir := filepath.Join(root, "build")
	buildVendor := filepath.Join(buildDir, "vendor")
	testutil.FailErr(t, "mkdir build/vendor", os.MkdirAll(buildVendor, 0o755))

	reg := newBudgetedRegistry(512)
	t.Cleanup(reg.CloseAll)
	_, _ = newNonrecursiveTestWatcher(t, reg, root)
	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	defer unreg()

	// Build three 128-directory batches with the only boundary (build + build/vendor)
	// in the first batch.
	batch1 := make([]WatchDirectory, 0, 128)
	batch1 = append(batch1, WatchDirectory{Path: buildDir}, WatchDirectory{Path: buildVendor})
	for i := range 126 {
		batch1 = append(batch1, WatchDirectory{Path: filepath.Join(root, fmt.Sprintf("b1-%03d", i))})
	}
	batch2 := make([]WatchDirectory, 0, 128)
	for i := range 128 {
		batch2 = append(batch2, WatchDirectory{Path: filepath.Join(root, fmt.Sprintf("b2-%03d", i))})
	}
	batch3 := make([]WatchDirectory, 0, 128)
	for i := range 128 {
		batch3 = append(batch3, WatchDirectory{Path: filepath.Join(root, fmt.Sprintf("b3-%03d", i))})
	}

	// Full catalog inventory first: unique first boundary root is "build" -> count == 1.
	fullCatalog := append([]WatchDirectory{{Path: root}}, batch1...)
	fullCatalog = append(fullCatalog, batch1[0]) // duplicate boundary entry
	fullCatalog = append(fullCatalog, batch2...)
	fullCatalog = append(fullCatalog, batch3...)
	reg.SeedExisting(t.Context(), root, fullCatalog)
	if got := reg.Coverage(root).PolicyUnwatched; got != 1 {
		t.Fatalf("catalog PolicyUnwatched = %d, want 1 unique first boundary root", got)
	}

	// Partial credential batches (including repeating batch1 and finishing with ordinary entries)
	// must neither overwrite nor increment catalog PolicyUnwatched.
	reg.SeedCredential(t.Context(), root, batch1)
	reg.SeedCredential(t.Context(), root, batch1)
	reg.SeedCredential(t.Context(), root, batch2)
	reg.SeedCredential(t.Context(), root, batch3)
	if got := reg.Coverage(root).PolicyUnwatched; got != 1 {
		t.Fatalf("partial credential seeds mutated catalog PolicyUnwatched to %d, want 1", got)
	}

	// Remove boundary and publish a new complete catalog inventory -> PolicyUnwatched becomes 0.
	testutil.FailErr(t, "remove build", os.RemoveAll(buildDir))
	afterRemoval := append([]WatchDirectory{{Path: root}}, batch2...)
	afterRemoval = append(afterRemoval, batch3...)
	reg.SeedExisting(t.Context(), root, afterRemoval)
	if got := reg.Coverage(root).PolicyUnwatched; got != 0 {
		t.Fatalf("catalog PolicyUnwatched after boundary removal = %d, want 0", got)
	}
}

func TestCredentialConsumerExcludesGitAndPrivatePaths(t *testing.T) {
	root := t.TempDir()
	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	w, _ := newNonrecursiveTestWatcher(t, reg, root)
	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	defer unreg()

	privateDir := filepath.Join(root, "build", "private-stage")
	testutil.FailErr(t, "mkdir private", os.MkdirAll(privateDir, 0o755))
	releasePrivate := HoldPrivateTree(privateDir)
	defer releasePrivate()

	credBefore := CurrentCredentialEpochByKey(PhysicalKey(root))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(root, "nested", ".git", "HEAD"), Op: fsnotify.Write})
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(privateDir, ".env"), Op: fsnotify.Write})
	if !CredentialEpochCurrentByKey(PhysicalKey(root), credBefore) {
		t.Fatal("excluded .git or private path advanced credential epoch")
	}
}

func TestCredentialConsumerRegistrationUnregisterInterleaving(t *testing.T) {
	root := t.TempDir()
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))

	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	w, fw := newNonrecursiveTestWatcher(t, reg, root)

	unreg1 := reg.RegisterCredentialRoot(t.Context(), root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: buildDir}})
	if !fw.HasWatch(buildDir) {
		t.Fatal("build dir not watched by initial credential consumer")
	}

	// Pause unreg1 right before it acquires w.mu to release watches, while a new
	// RegisterCredentialRoot acquires the same root concurrently.
	enteredRelease := make(chan struct{})
	resumeRelease := make(chan struct{})
	w.mu.Lock()
	w.cred.beforeReleaseHook = func() {
		close(enteredRelease)
		<-resumeRelease
	}
	w.mu.Unlock()

	unreg1Done := make(chan struct{})
	go func() {
		defer close(unreg1Done)
		unreg1()
	}()
	<-enteredRelease

	// Concurrent new registration starts while unreg1 is paused inside lifecycleMu.
	reg2Done := make(chan func(), 1)
	go func() {
		reg2Done <- reg.RegisterCredentialRoot(t.Context(), root)
	}()

	close(resumeRelease)
	<-unreg1Done
	unreg2 := <-reg2Done
	defer unreg2()

	// Clear hook and re-seed buildDir for consumer 2; consumer 2 MUST remain registered.
	w.mu.Lock()
	w.cred.beforeReleaseHook = nil
	w.mu.Unlock()
	if cov := reg.CredentialCoverage(root); !cov.Registered {
		t.Fatalf("stale unregister cleared live replacement consumer: %+v", cov)
	}
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: buildDir}})
	if !fw.HasWatch(buildDir) {
		t.Fatal("replacement consumer failed to watch buildDir")
	}

	// Verify subsequent rotation reaches credential epoch.
	credBefore := CurrentCredentialEpochByKey(PhysicalKey(root))
	envFile := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write env", os.WriteFile(envFile, []byte("TOKEN=interleave-1111\n"), 0o600))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: envFile, Op: fsnotify.Write})
	if CredentialEpochCurrentByKey(PhysicalKey(root), credBefore) {
		t.Fatal("rotation after register/unregister interleaving did not advance credential epoch")
	}

	// Final unregister releases buildDir and refunds descriptor accounting cleanly.
	unreg2()
	if fw.HasWatch(buildDir) {
		t.Fatal("buildDir watch leaked after final unregister")
	}
	if spent := reg.spentForTest(); spent != 1 {
		t.Fatalf("spent descriptors after final unregister = %d, want 1 (root only)", spent)
	}
}

// unanchoredFakePlatformWatcher omits anchoredPlatformWatcher so tests can
// verify that nonrecursive backends without fd-bound registration refuse
// unsafe path installation with explicit uncertainty and zero Add calls.
type unanchoredFakePlatformWatcher struct {
	inner *fakeNonrecursivePlatformWatcher
}

func (u *unanchoredFakePlatformWatcher) Add(path string) error     { return u.inner.Add(path) }
func (u *unanchoredFakePlatformWatcher) Remove(path string) error  { return u.inner.Remove(path) }
func (u *unanchoredFakePlatformWatcher) Close() error              { return u.inner.Close() }
func (u *unanchoredFakePlatformWatcher) WatchList() []string       { return u.inner.WatchList() }
func (u *unanchoredFakePlatformWatcher) HasWatch(path string) bool { return u.inner.HasWatch(path) }
func (u *unanchoredFakePlatformWatcher) EventChannel() <-chan fsnotify.Event {
	return u.inner.EventChannel()
}
func (u *unanchoredFakePlatformWatcher) ResyncChannel() <-chan struct{} {
	return u.inner.ResyncChannel()
}
func (u *unanchoredFakePlatformWatcher) ErrorChannel() <-chan error { return u.inner.ErrorChannel() }

func TestCredentialConsumerAncestorReplacementDuringAddLeavesZeroOutsideWatch(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	buildDir := filepath.Join(root, "build")
	buildSub := filepath.Join(buildDir, "sub")
	testutil.FailErr(t, "mkdir build/sub", os.MkdirAll(buildSub, 0o755))
	origInfo, err := os.Stat(buildSub)
	testutil.FailErr(t, "stat original build/sub", err)
	outsideInfo, err := os.Stat(outside)
	testutil.FailErr(t, "stat outside", err)

	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	_, fw := newNonrecursiveTestWatcher(t, reg, root)
	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	defer unreg()

	// Part 1: Identity-bound registration (AddAnchored): replace build/ with a
	// symlink to outside AND restore build/ before AddAnchored returns.
	// Because AddAnchored binds to the open root-confined dir fd, ZERO path Add
	// calls occur and the registered inode is strictly the original in-root dir.
	pathAddsBefore := fw.pathAddCalls
	swapped := false
	symlinkObserved := false
	backupDir := filepath.Join(root, "build-backup")
	fw.onAdd = func(path string) {
		if path == buildSub && !swapped {
			swapped = true
			testutil.FailErr(t, "rename build to backup", os.Rename(buildDir, backupDir))
			testutil.FailErr(t, "symlink build to outside", os.Symlink(outside, buildDir))
			linkInfo, lstatErr := os.Lstat(buildDir)
			testutil.FailErr(t, "lstat swapped symlink", lstatErr)
			if linkInfo.Mode()&os.ModeSymlink == 0 {
				t.Errorf("swapped buildDir is not a symlink during AddAnchored callback")
			}
			resolved, statErr := os.Stat(buildDir)
			testutil.FailErr(t, "stat swapped symlink target", statErr)
			if !os.SameFile(outsideInfo, resolved) {
				t.Errorf("swapped buildDir did not target outside during AddAnchored callback")
			}
			symlinkObserved = true
			testutil.FailErr(t, "remove swapped symlink", os.Remove(buildDir))
			testutil.FailErr(t, "restore build from backup", os.Rename(backupDir, buildDir))
		}
	}

	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: buildSub}})
	if !swapped || !symlinkObserved {
		t.Fatal("test hook did not observe active symlink replacement during AddAnchored")
	}
	if fw.pathAddCalls != pathAddsBefore {
		t.Fatalf("anchored registration invoked unanchored path Add (%d -> %d)", pathAddsBefore, fw.pathAddCalls)
	}
	registeredInfo := fw.watchedInodes[buildSub]
	if registeredInfo == nil || !os.SameFile(origInfo, registeredInfo) || os.SameFile(outsideInfo, registeredInfo) {
		t.Fatalf("anchored watch did not bind original in-root inode")
	}

	// Part 2: Non-anchored backend refuses unsafe path registration with
	// explicit uncertainty and ZERO Add calls on buildSub.
	root2 := t.TempDir()
	buildSub2 := filepath.Join(root2, "build", "sub")
	testutil.FailErr(t, "mkdir root2 build/sub", os.MkdirAll(buildSub2, 0o755))
	reg2 := newBudgetedRegistry(64)
	t.Cleanup(reg2.CloseAll)
	w2, fw2 := newNonrecursiveTestWatcher(t, reg2, root2)
	w2.watcher = &unanchoredFakePlatformWatcher{inner: fw2}
	unreg2 := reg2.RegisterCredentialRoot(t.Context(), root2)
	defer unreg2()

	pathAddsBefore2 := fw2.pathAddCalls
	beforeCov2 := reg2.CredentialCoverage(root2)
	reg2.SeedCredential(t.Context(), root2, []WatchDirectory{{Path: root2}, {Path: buildSub2}})
	if fw2.pathAddCalls != pathAddsBefore2 {
		t.Fatalf("unanchored backend installed path watch (%d -> %d), want 0 adds", pathAddsBefore2, fw2.pathAddCalls)
	}
	afterCov2 := reg2.CredentialCoverage(root2)
	if afterCov2.Complete || !afterCov2.RegistrationFailed || afterCov2.LossEpoch <= beforeCov2.LossEpoch {
		t.Fatalf("unanchored refusal did not record explicit uncertainty: before=%+v after=%+v", beforeCov2, afterCov2)
	}

	// Part 3: Persistent replacement during AddAnchored invalidates coverage
	// until reconciled, never reports current on the stale watch, and observes
	// a rotation inside the replacement once reconciled.
	root3 := t.TempDir()
	persistSub := filepath.Join(root3, "build", "sub")
	testutil.FailErr(t, "mkdir root3 build/sub", os.MkdirAll(persistSub, 0o755))
	reg3 := newBudgetedRegistry(64)
	t.Cleanup(reg3.CloseAll)
	w3, fw3 := newNonrecursiveTestWatcher(t, reg3, root3)
	unreg3 := reg3.RegisterCredentialRoot(t.Context(), root3)
	defer unreg3()

	persistOld := filepath.Join(root3, "build", "sub-old")
	var replacementInfo os.FileInfo
	replacedDuringAdd := false
	fw3.onAdd = func(path string) {
		if path == persistSub && !replacedDuringAdd {
			replacedDuringAdd = true
			testutil.FailErr(t, "rename persistSub away", os.Rename(persistSub, persistOld))
			testutil.FailErr(t, "mkdir replacement persistSub", os.MkdirAll(persistSub, 0o755))
			var err error
			replacementInfo, err = os.Stat(persistSub)
			testutil.FailErr(t, "stat replacement persistSub", err)
			testutil.FailErr(t, "write rotated env inside replacement", os.WriteFile(filepath.Join(persistSub, ".env"), []byte("TOKEN=persist-replaced-1111\n"), 0o600))
		}
	}
	beforeCov3 := reg3.CredentialCoverage(root3)
	reg3.SeedCredential(t.Context(), root3, []WatchDirectory{{Path: root3}, {Path: persistSub}})
	if !replacedDuringAdd || replacementInfo == nil {
		t.Fatal("persistent replacement hook did not fire")
	}
	afterPersistCov := reg3.CredentialCoverage(root3)
	if afterPersistCov.Complete || !afterPersistCov.RegistrationFailed || afterPersistCov.LossEpoch <= beforeCov3.LossEpoch {
		t.Fatalf("persistent replacement during AddAnchored left coverage current: before=%+v after=%+v", beforeCov3, afterPersistCov)
	}

	// Part 4: Already-watched old inode before delayed delivery: an existing
	// watch (shared with catalog consumer) is checked by os.SameFile; when the
	// directory was replaced on disk before event delivery, re-seeding swaps
	// the physical watch to the replacement inode, preserves the catalog
	// consumer, invalidates coverage until reconciled, and delivers rotations
	// inside the replacement after reconciliation.
	w3.mu.Lock()
	w3.watchOwners[persistSub] = watchConsumerCatalog | watchConsumerCredential
	w3.mu.Unlock()

	tok1 := reg3.BeginCredentialSeed(root3)
	reg3.SeedCredential(t.Context(), root3, []WatchDirectory{{Path: root3}, {Path: persistSub}})
	reg3.EndCredentialSeed(root3, tok1)
	covAfterSwap := reg3.CredentialCoverage(root3)
	if covAfterSwap.Complete || !covAfterSwap.RegistrationFailed || covAfterSwap.LossEpoch <= afterPersistCov.LossEpoch {
		t.Fatalf("already-watched inode mismatch did not invalidate coverage before reconciliation: prev=%+v after=%+v", afterPersistCov, covAfterSwap)
	}
	if !os.SameFile(replacementInfo, fw3.watchedInodes[persistSub]) {
		t.Fatalf("physical watch was not updated to replacement inode")
	}
	w3.mu.Lock()
	ownersAfterSwap := w3.consumersOfLocked(persistSub)
	w3.mu.Unlock()
	if ownersAfterSwap&(watchConsumerCatalog|watchConsumerCredential) != (watchConsumerCatalog | watchConsumerCredential) {
		t.Fatalf("watch replacement dropped existing consumer: owners=%v", ownersAfterSwap)
	}

	// Reconcile once the replacement inode is watched: coverage becomes complete
	// and subsequent rotation inside the replacement advances the credential epoch.
	tok2 := reg3.BeginCredentialSeed(root3)
	reg3.SeedCredential(t.Context(), root3, []WatchDirectory{{Path: root3}, {Path: persistSub}})
	reg3.EndCredentialSeed(root3, tok2)
	if covReconciled := reg3.CredentialCoverage(root3); !covReconciled.Complete || covReconciled.RegistrationFailed {
		t.Fatalf("reconciled coverage after replacement not complete: %+v", covReconciled)
	}
	credBefore3 := CurrentCredentialEpochByKey(PhysicalKey(root3))
	envFile3 := filepath.Join(persistSub, ".env")
	testutil.FailErr(t, "rotate env in replacement", os.WriteFile(envFile3, []byte("TOKEN=persist-rotated-2222\n"), 0o600))
	w3.handleWatcherEvent(t.Context(), fsnotify.Event{Name: envFile3, Op: fsnotify.Write})
	if CredentialEpochCurrentByKey(PhysicalKey(root3), credBefore3) {
		t.Fatal("rotation inside reconciled replacement did not advance credential epoch")
	}
}

func TestCredentialConsumerCatalogFirstReuseAndReplacement(t *testing.T) {
	// Scenario A: Catalog-first Add binds dirA, then dirA is replaced on disk
	// with dirB BEFORE Add returns (with no event delivered yet). Because
	// path-based addDirFor must never populate trusted watchedInfo from a
	// post-Add Lstat, credential seed upgrades via AddAnchored, detects the
	// inode mismatch, replaces the watch to dirB while preserving catalog
	// ownership, and refuses to report coverage current until reconciled.
	root := t.TempDir()
	targetDir := filepath.Join(root, "pkg")
	unchangedDir := filepath.Join(root, "stable")
	failDir := filepath.Join(root, "keep-catalog")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(targetDir, 0o755))
	testutil.FailErr(t, "mkdir stable", os.MkdirAll(unchangedDir, 0o755))
	testutil.FailErr(t, "mkdir keep-catalog", os.MkdirAll(failDir, 0o755))

	reg := newBudgetedRegistry(64)
	t.Cleanup(reg.CloseAll)
	w, fw := newNonrecursiveTestWatcher(t, reg, root)

	oldBackup := filepath.Join(root, "pkg-old")
	var dirBInfo os.FileInfo
	replacedBeforeReturn := false
	fw.onAdd = func(path string) {
		if path == targetDir && !replacedBeforeReturn {
			replacedBeforeReturn = true
			testutil.FailErr(t, "rename pkg away", os.Rename(targetDir, oldBackup))
			testutil.FailErr(t, "mkdir replacement pkg", os.MkdirAll(targetDir, 0o755))
			var err error
			dirBInfo, err = os.Stat(targetDir)
			testutil.FailErr(t, "stat replacement pkg", err)
			testutil.FailErr(t, "write env in replacement pkg", os.WriteFile(filepath.Join(targetDir, ".env"), []byte("TOKEN=cat-first-1111\n"), 0o600))
		}
	}

	reg.SeedExisting(t.Context(), root, []WatchDirectory{
		{Path: root}, {Path: targetDir}, {Path: unchangedDir}, {Path: failDir},
	})
	fw.onAdd = nil
	if !replacedBeforeReturn || dirBInfo == nil {
		t.Fatal("catalog-first replacement hook did not fire")
	}
	if !reg.Coverage(root).Complete {
		t.Fatalf("catalog coverage not complete after SeedExisting: %+v", reg.Coverage(root))
	}

	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	defer unreg()

	// Scenario B: Unchanged catalog-first directory converges in ONE pass
	// without bumping LossEpoch or failing registration.
	beforeStable := reg.CredentialCoverage(root)
	tokStable := reg.BeginCredentialSeed(root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: unchangedDir}})
	reg.EndCredentialSeed(root, tokStable)
	afterStable := reg.CredentialCoverage(root)
	if !afterStable.Complete || afterStable.RegistrationFailed || afterStable.LossEpoch != beforeStable.LossEpoch {
		t.Fatalf("unchanged catalog-first dir failed one-pass convergence: before=%+v after=%+v", beforeStable, afterStable)
	}

	// Now seed the replaced catalog-first directory: must NOT reuse dirA as
	// current; must upgrade watch to dirB, preserve catalog ownership, and
	// require reconciliation before reporting current.
	beforeReplaced := reg.CredentialCoverage(root)
	tokReplaced := reg.BeginCredentialSeed(root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: targetDir}})
	reg.EndCredentialSeed(root, tokReplaced)
	afterReplaced := reg.CredentialCoverage(root)
	if afterReplaced.Complete || !afterReplaced.RegistrationFailed || afterReplaced.LossEpoch <= beforeReplaced.LossEpoch {
		t.Fatalf("replaced catalog-first dir reported current before reconciliation: before=%+v after=%+v", beforeReplaced, afterReplaced)
	}
	if !os.SameFile(dirBInfo, fw.watchedInodes[targetDir]) {
		t.Fatalf("credential seed did not upgrade physical watch to replacement inode")
	}
	w.mu.Lock()
	owners := w.consumersOfLocked(targetDir)
	w.mu.Unlock()
	if owners&(watchConsumerCatalog|watchConsumerCredential) != (watchConsumerCatalog | watchConsumerCredential) {
		t.Fatalf("catalog-first upgrade lost consumer ownership: %v", owners)
	}

	// Reconcile once dirB is bound: coverage becomes complete and rotation
	// inside dirB advances the credential epoch.
	tokReconcile := reg.BeginCredentialSeed(root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: targetDir}, {Path: unchangedDir}})
	reg.EndCredentialSeed(root, tokReconcile)
	if cov := reg.CredentialCoverage(root); !cov.Complete || cov.RegistrationFailed {
		t.Fatalf("reconciled catalog-first replacement not complete: %+v", cov)
	}
	// Non-boundary directory pkg notifies on the shared epoch observed by both
	// catalog and credential consumers.
	sharedBefore := CurrentEpoch(root)
	envPath := filepath.Join(targetDir, ".env")
	testutil.FailErr(t, "rotate env in replacement pkg", os.WriteFile(envPath, []byte("TOKEN=cat-first-2222\n"), 0o600))
	w.handleWatcherEvent(t.Context(), fsnotify.Event{Name: envPath, Op: fsnotify.Write})
	if EpochCurrent(root, sharedBefore) {
		t.Fatal("rotation inside reconciled replacement pkg did not advance shared worktree epoch")
	}

	// Scenario C: Failed anchored replacement on an existing catalog watch must
	// record credential uncertainty WITHOUT dropping the catalog consumer's
	// physical watch or catalog coverage.
	fw.mu.Lock()
	fw.failOn[failDir] = errors.New("injected anchored add failure")
	fw.mu.Unlock()
	beforeFail := reg.CredentialCoverage(root)
	reg.SeedCredential(t.Context(), root, []WatchDirectory{{Path: root}, {Path: failDir}})
	afterFail := reg.CredentialCoverage(root)
	if afterFail.Complete || !afterFail.RegistrationFailed || afterFail.LossEpoch <= beforeFail.LossEpoch {
		t.Fatalf("failed replacement did not record credential uncertainty: before=%+v after=%+v", beforeFail, afterFail)
	}
	if !fw.HasWatch(failDir) {
		t.Fatal("failed credential replacement removed existing catalog physical watch")
	}
	w.mu.Lock()
	_, stillWatched := w.watched[failDir]
	failOwners := w.consumersOfLocked(failDir)
	w.mu.Unlock()
	if !stillWatched || failOwners&watchConsumerCatalog == 0 {
		t.Fatalf("failed credential replacement dropped catalog watch/ownership: watched=%v owners=%v", stillWatched, failOwners)
	}
	if !reg.Coverage(root).Complete {
		t.Fatalf("failed credential replacement broke catalog coverage: %+v", reg.Coverage(root))
	}
}

func TestCredentialBoundaryEventStaysBoundToOwningDebouncerAcrossLifetimeReplacement(t *testing.T) {
	root := t.TempDir()
	envPath := filepath.Join(root, ".env")
	testutil.FailErr(t, "write .env", os.WriteFile(envPath, []byte("TOKEN=old-lifetime-1111\n"), 0o600))
	key := physicalDir(root)

	// Use a test-local streamLifetimes so retiring lifetimes never affects the
	// process-wide watcherLifetimes used by other repochange tests.
	var lifetimes streamLifetimes

	// Acquire lifetime 1 and bind oldWatcher directly to oldReg.credDebounce.
	// Register cleanup immediately so early fatal exits always release the lifetime.
	releaseOld := lifetimes.acquire()
	var releaseOldOnce sync.Once
	retireOld := func(ctx context.Context) error {
		var err error
		releaseOldOnce.Do(func() { err = releaseOld(ctx) })
		return err
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = retireOld(ctx)
	})

	oldReg := lifetimes.registry()
	oldDebounce := oldReg.credDebounce
	oldDebounce.mu.Lock()
	oldDebounce.delay = time.Hour
	oldDebounce.mu.Unlock()
	oldWatcher := &worktreeWatcher{
		root: root,
		cred: credentialWatchState{registered: true, debounce: oldDebounce},
	}

	// 1. Before retirement: oldWatcher delivers into its owning oldReg.credDebounce.
	oldWatcher.handleCredentialBoundaryEvent(t.Context(), fsnotify.Event{Name: envPath, Op: fsnotify.Write}, ".env")
	oldDebounce.mu.Lock()
	_, queuedInOld := oldDebounce.pending[key]
	oldDebounce.mu.Unlock()
	if !queuedInOld {
		t.Fatal("old watcher did not queue credential boundary event in its own oldReg.credDebounce before retirement")
	}

	// 2. Retire lifetime 1 and acquire replacement lifetime 2 so lifetimes.registry()
	// points to a distinct newReg with its own newReg.credDebounce.
	testutil.FailErr(t, "release old lifetime", retireOld(t.Context()))
	releaseNew := lifetimes.acquire()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = releaseNew(ctx)
	})

	newReg := lifetimes.registry()
	if newReg == oldReg || newReg.credDebounce == oldDebounce {
		t.Fatal("expected distinct replacement watcher registry and credDebounce after lifetime replacement")
	}
	newReg.credDebounce.mu.Lock()
	newReg.credDebounce.delay = time.Hour
	newReg.credDebounce.mu.Unlock()

	// 3. After replacement: a late event from oldWatcher must be rejected by its
	// retired oldDebounce and must never cross over into newReg.credDebounce.
	oldWatcher.handleCredentialBoundaryEvent(t.Context(), fsnotify.Event{Name: envPath, Op: fsnotify.Write}, ".env")

	newReg.credDebounce.mu.Lock()
	_, leakedToNew := newReg.credDebounce.pending[key]
	newActive := len(newReg.credDebounce.active)
	newReg.credDebounce.mu.Unlock()
	if leakedToNew || newActive != 0 {
		t.Fatalf("old watcher leaked credential boundary event into replacement lifetime debouncer: pending=%v active=%d", leakedToNew, newActive)
	}

	oldDebounce.mu.Lock()
	oldClosed := oldDebounce.closed
	_, acceptedAfterRetire := oldDebounce.pending[key]
	oldActive := len(oldDebounce.active)
	oldDebounce.mu.Unlock()
	if !oldClosed || acceptedAfterRetire || oldActive != 0 {
		t.Fatalf("retired oldDebounce did not reject late event cleanly: closed=%v pending=%v active=%d", oldClosed, acceptedAfterRetire, oldActive)
	}
}
