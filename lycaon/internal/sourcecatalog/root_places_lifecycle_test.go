package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func indexPaths(t *testing.T, reader *IndexReader) []string {
	t.Helper()
	paths, err := reader.FilePathsPage(t.Context(), FileScope{}, "", 64)
	testutil.FailErr(t, "list index", err)
	slices.Sort(paths)
	return paths
}

func TestReleaseRepointReattachServesNewFolder(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "from_a.go", "DECL function FromA\n")
	writeIndexFile(t, dirB, "from_b.go", "DECL function FromB\n")

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := t.Context()

	// Populate list, index, and declarations on dirA.
	list1, settled1, err := catalog.ObserveWithin(ctx, "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "initial ObserveWithin", err)
	if !settled1 || len(list1.Entries) != 1 || list1.Entries[0].Path != "from_a.go" {
		t.Fatalf("initial list settled=%v entries=%+v, want from_a.go", settled1, list1.Entries)
	}
	idx1, _, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "initial OpenIndex", err)
	gotIdx1 := indexPaths(t, idx1)
	testutil.FailErr(t, "close idx1", idx1.Close())
	if !slices.Equal(gotIdx1, []string{"from_a.go"}) {
		t.Fatalf("initial index = %v, want [from_a.go]", gotIdx1)
	}
	decl1, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: linkRoot, Extractor: ext})
	testutil.FailErr(t, "initial EnumerateDeclarations", err)
	if len(decl1.Rows) != 1 || decl1.Rows[0].Name != "FromA" {
		t.Fatalf("initial decls = %+v, want [FromA]", decl1.Rows)
	}

	// Detach root, repoint link -> dirB, then re-attach.
	testutil.FailErr(t, "ReleaseTreeRoot", catalog.Trees.ReleaseTreeRoot(ctx, linkPath))
	testutil.FailErr(t, "remove old link", os.Remove(linkPath))
	testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))

	list2, settled2, err := catalog.ObserveWithin(ctx, "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "reattached ObserveWithin", err)
	if !settled2 || len(list2.Entries) != 1 || list2.Entries[0].Path != "from_b.go" {
		t.Fatalf("reattached list settled=%v entries=%+v, want settled [from_b.go]", settled2, list2.Entries)
	}
	idx2, _, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "reattached OpenIndex", err)
	gotIdx2 := indexPaths(t, idx2)
	testutil.FailErr(t, "close idx2", idx2.Close())
	if !slices.Equal(gotIdx2, []string{"from_b.go"}) {
		t.Fatalf("reattached index = %v, want [from_b.go]", gotIdx2)
	}
	decl2, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: linkRoot, Extractor: ext})
	testutil.FailErr(t, "reattached EnumerateDeclarations", err)
	if len(decl2.Rows) != 1 || decl2.Rows[0].Name != "FromB" {
		t.Fatalf("reattached decls = %+v, want [FromB]", decl2.Rows)
	}
}

func TestPartialReconcileNeverStampsOldFolderFilesWithNewPlace(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "old_a.txt", "old-a")
	writeIndexFile(t, dirA, "shared.txt", "v1")
	writeIndexFile(t, dirA, "shared.go", "DECL function DeclFromA\n")
	writeIndexFile(t, dirB, "new_b.txt", "new-b")
	writeIndexFile(t, dirB, "shared.txt", "v1")
	writeIndexFile(t, dirB, "shared.go", "DECL function DeclFromB\n")
	// Match mtime and size on shared.go so CatalogMetaOnly prefix comparison
	// would falsely reuse dirA's row unless placeStamp forces a full refresh.
	sharedInfoA, err := os.Stat(filepath.Join(dirA, "shared.go"))
	testutil.FailErr(t, "stat dirA/shared.go", err)
	testutil.FailErr(t, "chtimes dirB/shared.go", os.Chtimes(filepath.Join(dirB, "shared.go"), sharedInfoA.ModTime(), sharedInfoA.ModTime()))
	ext := &stubDeclExtractor{version: "test-v1"}

	ctx := t.Context()
	repochange.EnsureRoot(ctx, dirA)
	t.Cleanup(func() { repochange.CloseRoot(dirA) })
	repochange.EnsureRoot(ctx, dirB)
	t.Cleanup(func() { repochange.CloseRoot(dirB) })

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))
	repochange.EnsureRoot(ctx, linkPath)
	t.Cleanup(func() { repochange.CloseRoot(linkPath) })
	linkRoot := Root{ID: "link", Path: linkPath}

	// Warm both catalog list and index store on dirA.
	list1, settled1, err := catalog.ObserveWithin(ctx, "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "initial ObserveWithin", err)
	if !settled1 {
		// Opening watch resync may have arrived concurrently; observe once more.
		list1, settled1, err = catalog.ObserveWithin(ctx, "p1", []Root{linkRoot}, 5*time.Second)
		testutil.FailErr(t, "retry initial ObserveWithin", err)
	}
	if !settled1 || len(list1.Entries) != 3 {
		t.Fatalf("initial list settled=%v entries=%+v, want 3 entries", settled1, list1.Entries)
	}
	idx1, _, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "initial OpenIndex", err)
	gotIdx1 := indexPaths(t, idx1)
	testutil.FailErr(t, "close idx1", idx1.Close())
	if !slices.Equal(gotIdx1, []string{"old_a.txt", "shared.go", "shared.txt"}) {
		t.Fatalf("initial index = %v, want [old_a.txt shared.go shared.txt]", gotIdx1)
	}
	decl1, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: linkRoot, Extractor: ext})
	testutil.FailErr(t, "initial EnumerateDeclarations", err)
	if len(decl1.Rows) != 1 || decl1.Rows[0].Name != "DeclFromA" {
		t.Fatalf("initial decls = %+v, want [DeclFromA]", decl1.Rows)
	}

	// Hold marking after the move is recorded in places.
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

	// Repoint link -> dirB and record the move via a second project while marking is held.
	testutil.FailErr(t, "remove old link", os.Remove(linkPath))
	testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))

	p2Done := make(chan error, 1)
	go func() {
		_, err := catalog.Snapshot(ctx, "p2", []Root{linkRoot})
		p2Done <- err
	}()
	select {
	case <-inOnMoved:
	case <-time.After(5 * time.Second):
		t.Fatal("p2 build never entered onPlaceMoved")
	}

	// Deliver a single-path edit to shared.txt on dirB while marking is still held.
	writeIndexFile(t, dirB, "shared.txt", "v2")
	catalog.invalidateRootChangeResolved(dirB, []string{"shared.txt"}, repochange.StructuralPathSet{})

	// Reconcile both catalog list and index store while marking is still held:
	// neither may settle with old_a.txt!
	list2, settled2, err := catalog.ObserveWithin(ctx, "p1", []Root{linkRoot}, 5*time.Second)
	testutil.FailErr(t, "ObserveWithin after single-path edit", err)
	if settled2 {
		for _, e := range list2.Entries {
			if e.Path == "old_a.txt" {
				t.Fatalf("catalog settled with old folder file after single-path edit: %+v", list2.Entries)
			}
		}
	}

	idx2, status2, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "OpenIndex after single-path edit", err)
	gotIdx2 := indexPaths(t, idx2)
	testutil.FailErr(t, "close idx2", idx2.Close())
	if status2.State == StateReady && !status2.Refreshing && slices.Contains(gotIdx2, "old_a.txt") {
		t.Fatalf("index store settled with old folder file after single-path edit: %v", gotIdx2)
	}
	decl2, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: linkRoot, Extractor: ext})
	testutil.FailErr(t, "EnumerateDeclarations while onPlaceMoved held", err)
	if len(decl2.Rows) != 1 || decl2.Rows[0].Name != "DeclFromB" {
		t.Fatalf("declarations reused old folder row while onPlaceMoved held: %+v, want [DeclFromB]", decl2.Rows)
	}

	unlockOnMoved()
	testutil.FailErr(t, "p2 Snapshot after release", <-p2Done)
}

func TestLinkOnlyProjectCompleteWatchNoExtraFullScanAndOneAfterMove(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(catalog.follow())

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	writeIndexFile(t, dirA, "a.txt", "alpha")
	writeIndexFile(t, dirB, "b.txt", "beta")

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	ctx := t.Context()
	// Watch ONLY through the symlink path (never directly on dirA).
	repochange.EnsureRoot(ctx, linkPath)
	t.Cleanup(func() { repochange.CloseRoot(linkPath) })
	deadline := time.Now().Add(3 * time.Second)
	for !repochange.Coverage(linkPath).Complete && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !repochange.Coverage(linkPath).Complete {
		t.Skip("platform watcher did not achieve complete coverage on temp dir")
	}

	idx1, status1, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "initial OpenIndex", err)
	gen1 := status1.Revision
	got1 := indexPaths(t, idx1)
	testutil.FailErr(t, "close idx1", idx1.Close())
	if !slices.Equal(got1, []string{"a.txt"}) {
		t.Fatalf("initial index = %v, want [a.txt]", got1)
	}

	// Age ValidatedAt past CoverageRevalidationInterval: with complete watch on
	// linkPath, OpenIndex must NOT perform another full walk.
	store, err := catalog.Trees.indexStore(ctx, "p1", linkRoot)
	testutil.FailErr(t, "lookup indexStore", err)
	store.mu.Lock()
	store.status.ValidatedAt = time.Now().Add(-repochange.CoverageRevalidationInterval - time.Minute)
	store.mu.Unlock()

	idx2, status2, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "revalidated OpenIndex", err)
	gen2 := status2.Revision
	testutil.FailErr(t, "close idx2", idx2.Close())
	if gen2 != gen1 {
		t.Fatalf("link-only project with complete watch ran unnecessary full walk: gen %d -> %d", gen1, gen2)
	}

	// Repoint link -> dirB: watch under old link must NOT count as complete for dirB,
	// so after place detection / revalidation, exactly one full walk runs and serves b.txt.
	testutil.FailErr(t, "remove old link", os.Remove(linkPath))
	testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))
	store.mu.Lock()
	store.status.ValidatedAt = time.Now().Add(-repochange.CoverageRevalidationInterval - time.Minute)
	store.mu.Unlock()

	idx3, status3, err := catalog.Trees.OpenIndex(ctx, "p1", linkRoot, 5*time.Second)
	testutil.FailErr(t, "moved OpenIndex", err)
	gen3 := status3.Revision
	got3 := indexPaths(t, idx3)
	testutil.FailErr(t, "close idx3", idx3.Close())
	if !slices.Equal(got3, []string{"b.txt"}) {
		t.Fatalf("after link move index = %v, want [b.txt]", got3)
	}
	if gen3 != gen2+1 {
		t.Fatalf("after link move generations = %d -> %d, want exactly one full walk (%d)", gen2, gen3, gen2+1)
	}
}

func TestRootReleaseDuringBuildStopsWaitersAndIsolatesReattach(t *testing.T) {
	stages := []string{"before_pass_taken", "during_walk", "before_publish"}
	modes := []bool{false, true} // false = release only, true = release and reattach at dirB

	for _, stage := range stages {
		for _, reattach := range modes {
			name := stage + "/release_only"
			if reattach {
				name = stage + "/release_and_reattach"
			}
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				dirA := filepath.Join(base, "dirA")
				dirB := filepath.Join(base, "dirB")
				linkPath := filepath.Join(base, "link")
				testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
				testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
				testutil.FailErr(t, "write only_a.go", os.WriteFile(filepath.Join(dirA, "only_a.go"), []byte("package a\n"), 0o644))
				testutil.FailErr(t, "write only_b.go", os.WriteFile(filepath.Join(dirB, "only_b.go"), []byte("package b\n"), 0o644))
				testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))

				catalog := New()
				catalog.Trees.treeDir = t.TempDir()
				t.Cleanup(catalog.follow())
				root := Root{ID: "r1", Path: linkPath}

				entered := make(chan struct{})
				releaseHold := make(chan struct{})
				var holdOnce sync.Once
				var brokerRelease func()

				switch stage {
				case "before_pass_taken":
					// Hold the root's metadata lane in the broker so the first build
					// blocks in admitMetadata before reconcile is ever taken.
					_, rel, err := admitMetadata(t.Context(), catalog.Trees.broker, backgroundwork.Request{
						Lane:      linkPath,
						Priority:  backgroundwork.PriorityInteractive,
						Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
					}, catalog.Trees.volumesBelow(linkPath), linkPath)
					testutil.FailErr(t, "hold broker lane", err)
					brokerRelease = rel
					t.Cleanup(func() {
						if brokerRelease != nil {
							brokerRelease()
						}
					})
				case "during_walk":
					origBuild := catalog.build
					catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
						shouldHold := false
						holdOnce.Do(func() { shouldHold = true })
						if shouldHold {
							close(entered)
							select {
							case <-releaseHold:
							case <-ctx.Done():
								return Snapshot{Roots: roots}, ctx.Err()
							}
						}
						return origBuild(ctx, roots, policy)
					}
				case "before_publish":
					catalog.beforeBuildPublish = func(string) {
						shouldHold := false
						holdOnce.Do(func() { shouldHold = true })
						if shouldHold {
							close(entered)
							<-releaseHold
						}
					}
				}

				waitDone := make(chan error, 1)
				go func() {
					waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					_, err := catalog.Snapshot(waitCtx, "p1", []Root{root})
					waitDone <- err
				}()

				if stage == "before_pass_taken" {
					deadline := time.Now().Add(3 * time.Second)
					for {
						catalog.mu.Lock()
						rec := catalog.records[rootKey("p1", root)]
						hasBuild := rec != nil && rec.build != nil
						catalog.mu.Unlock()
						if hasBuild {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("timed out waiting for first build to start")
						}
						time.Sleep(5 * time.Millisecond)
					}
				} else {
					select {
					case <-entered:
					case <-time.After(5 * time.Second):
						t.Fatalf("timed out waiting for build to reach %s", stage)
					}
				}

				// Release the root while the build is held.
				testutil.FailErr(t, "release root", catalog.Trees.ReleaseTreeRoot(t.Context(), linkPath))

				if reattach {
					// Repoint link to dirB and start a new build while the old build
					// may still be unwinding.
					testutil.FailErr(t, "remove link", os.Remove(linkPath))
					testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))
				}

				// Release the hold (if any) so before_publish / broker lane can unwind.
				close(releaseHold)
				if brokerRelease != nil {
					brokerRelease()
					brokerRelease = nil
				}

				// Waiter on the released build must receive an answer promptly.
				select {
				case err := <-waitDone:
					if err == nil {
						t.Fatal("waiter on released build unexpectedly succeeded")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("waiter on released build did not wake promptly after release")
				}

				if !reattach {
					// No stale place recorded by the released build may remain.
					if got := catalog.Trees.places.known(linkPath); got != "" {
						t.Fatalf("released build left stale place %q recorded", got)
					}
					return
				}

				// New build on re-attached dirB must settle ONLY with dirB's files.
				snap, err := catalog.Snapshot(t.Context(), "p1", []Root{root})
				testutil.FailErr(t, "reattached snapshot", err)
				var paths []string
				for _, e := range snap.Entries {
					paths = append(paths, e.Path)
				}
				if !slices.Equal(paths, []string{"only_b.go"}) {
					t.Fatalf("reattached snapshot entries = %v, want [only_b.go]", paths)
				}
			})
		}
	}
}

func TestDeclIndexPhysicalDirInvalidatesAcrossSuspendAndFreshCatalog(t *testing.T) {
	run := func(t *testing.T, mode string) {
		base := t.TempDir()
		dirA := filepath.Join(base, "dirA")
		dirB := filepath.Join(base, "dirB")
		linkPath := filepath.Join(base, "link")
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
		testutil.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
		contentA := "DECL function DeclFromA\n"
		contentB := "DECL function DeclFromB\n"
		fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		testutil.FailErr(t, "write dirA/shared.go", os.WriteFile(filepath.Join(dirA, "shared.go"), []byte(contentA), 0o644))
		testutil.FailErr(t, "write dirB/shared.go", os.WriteFile(filepath.Join(dirB, "shared.go"), []byte(contentB), 0o644))
		testutil.FailErr(t, "chtimes dirA/shared.go", os.Chtimes(filepath.Join(dirA, "shared.go"), fixedTime, fixedTime))
		testutil.FailErr(t, "chtimes dirB/shared.go", os.Chtimes(filepath.Join(dirB, "shared.go"), fixedTime, fixedTime))
		testutil.FailErr(t, "symlink dirA", os.Symlink(dirA, linkPath))

		sharedTreeDir := t.TempDir()
		root := Root{ID: "r1", Path: linkPath}
		ext := &stubDeclExtractor{version: "test-v1"}
		ctx := t.Context()

		cat1 := New()
		cat1.Trees.treeDir = sharedTreeDir
		t.Cleanup(cat1.follow())

		resA, err := cat1.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: ext, Limit: 32,
		})
		testutil.FailErr(t, "initial decls on dirA", err)
		var namesA []string
		for _, r := range resA.Rows {
			namesA = append(namesA, r.Name)
		}
		if !slices.Equal(namesA, []string{"DeclFromA"}) {
			t.Fatalf("initial decls = %v, want [DeclFromA]", namesA)
		}

		var cat2 *Catalog
		switch mode {
		case "suspend_repoint_resume":
			cat1.Trees.SuspendProjectStores("p1")
			testutil.FailErr(t, "remove link", os.Remove(linkPath))
			testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))
			cat2 = cat1
		case "fresh_catalog_same_dir":
			testutil.FailErr(t, "drain cat1", cat1.Trees.Drain(ctx))
			testutil.FailErr(t, "remove link", os.Remove(linkPath))
			testutil.FailErr(t, "repoint link to dirB", os.Symlink(dirB, linkPath))
			cat2 = New()
			cat2.Trees.treeDir = sharedTreeDir
			t.Cleanup(cat2.follow())
		}

		resB, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: ext, Limit: 32,
		})
		testutil.FailErr(t, "decl after repoint", err)
		var namesB []string
		for _, r := range resB.Rows {
			namesB = append(namesB, r.Name)
		}
		if !slices.Equal(namesB, []string{"DeclFromB"}) {
			t.Fatalf("after %s decls = %v, want [DeclFromB]", mode, namesB)
		}
	}

	t.Run("suspend_repoint_resume", func(t *testing.T) { run(t, "suspend_repoint_resume") })
	t.Run("fresh_catalog_same_dir", func(t *testing.T) { run(t, "fresh_catalog_same_dir") })
}
