package projectcontrib

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/projectroot"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInventoryReusesDiscoveryAndReadsCurrentContent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonical root", err)
	i := NewInventory()
	t.Cleanup(i.Close)
	var walks atomic.Int32
	i.walk = func(ctx context.Context, root string) ([]governance.ResolvedAgentsMD, error) {
		walks.Add(1)
		return governance.ListIndex(ctx, root)
	}
	write := func(rel, text string) {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, rel), []byte(text), 0o600))
	}
	scan := func() Surface {
		m, err := i.Scan(t.Context(), []string{root})
		testutil.FailErr(t, "scan", err)
		found, _ := m.Surface(SurfaceAgentsMD)
		return found
	}
	write("AGENTS.md", "first")
	startInventoryWatch(t, root)
	first := scan()
	for range 10 {
		scan()
	}
	if walks.Load() != 1 {
		t.Fatalf("warm reads walked %d times", walks.Load())
	}
	write("AGENTS.md", "changed")
	if scan().Files[0].Content == first.Files[0].Content {
		t.Fatal("captured content was stale")
	}
	write("ordinary.txt", "edit")
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"ordinary.txt"}})
	scan()
	if walks.Load() != 1 {
		t.Fatal("ordinary file edit walked the repository")
	}
	write("new/sub/AGENTS.md", "nested")
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"new"}})
	if scan().Count != 2 {
		t.Fatal("new subtree was not discovered")
	}
	if walks.Load() != 2 {
		t.Fatalf("subtree discovery walks = %d", walks.Load())
	}
	testutil.FailErr(t, "remove nested guidance", os.Remove(filepath.Join(root, "new/sub/AGENTS.md")))
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"new/sub/AGENTS.md"}})
	if scan().Count != 1 {
		t.Fatal("removed instruction remains in inventory")
	}
}

func TestInventoryServesRecentIndexToStatusReadsWhileDirty(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonical root", err)
	i := NewInventory()
	t.Cleanup(i.Close)
	var walks atomic.Int32
	i.walk = func(ctx context.Context, root string) ([]governance.ResolvedAgentsMD, error) {
		walks.Add(1)
		return governance.ListIndex(ctx, root)
	}
	testutil.FailErr(t, "write guidance", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("first"), 0o600))
	count := func(m Manifest) int { found, _ := m.Surface(SurfaceAgentsMD); return found.Count }
	recent, err := i.ScanRecent(t.Context(), []string{root}, time.Hour)
	testutil.FailErr(t, "cold status read", err)
	if count(recent) != 1 || walks.Load() != 1 {
		t.Fatalf("cold status read: count=%d walks=%d", count(recent), walks.Load())
	}
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "new/sub"), 0o755))
	testutil.FailErr(t, "write nested", os.WriteFile(filepath.Join(root, "new/sub/AGENTS.md"), []byte("nested"), 0o600))
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"new"}})
	// A status read inside the window answers from the recent index without a walk.
	recent, err = i.ScanRecent(t.Context(), []string{root}, time.Hour)
	testutil.FailErr(t, "recent status read", err)
	if count(recent) != 1 || walks.Load() != 1 {
		t.Fatalf("recent status read: count=%d walks=%d", count(recent), walks.Load())
	}
	// Acting on the inventory always reads current discovery.
	fresh, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "fresh scan", err)
	if count(fresh) != 2 || walks.Load() != 2 {
		t.Fatalf("fresh scan: count=%d walks=%d", count(fresh), walks.Load())
	}
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"new"}})
	i.mu.Lock()
	for _, entry := range i.roots {
		entry.validated = time.Now().Add(-time.Hour)
	}
	i.mu.Unlock()
	// Past the window a status read walks like any other.
	if _, err := i.ScanRecent(t.Context(), []string{root}, time.Minute); err != nil {
		t.Fatalf("aged status read: %v", err)
	}
	if walks.Load() != 3 {
		t.Fatalf("aged status read walks = %d", walks.Load())
	}
}

func TestInventorySharesCanonicalRootsAndReceivesWatcherPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonical root", err)
	alias := filepath.Join(t.TempDir(), "linked-root")
	testutil.FailErr(t, "link root", os.Symlink(root, alias))
	i := NewInventory()
	t.Cleanup(i.Close)
	_, err = i.Scan(t.Context(), []string{alias})
	testutil.FailErr(t, "scan linked root", err)
	testutil.FailErr(t, "write guidance", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("new guidance"), 0o600))
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"AGENTS.md"}})
	manifest, err := i.Scan(t.Context(), []string{alias})
	testutil.FailErr(t, "scan updated linked root", err)
	surface, _ := manifest.Surface(SurfaceAgentsMD)
	i.mu.Lock()
	rootCount := len(i.roots)
	i.mu.Unlock()
	if surface.Count != 1 || rootCount != 1 {
		t.Fatalf("linked root inventory: count=%d roots=%d", surface.Count, rootCount)
	}
}

func TestInventorySharesColdReadAndAllowsWaiterCancellation(t *testing.T) {
	i := NewInventory()
	t.Cleanup(i.Close)
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	var walks atomic.Int32
	i.walk = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
		if walks.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil, nil
	}
	// Non-recursive watch coverage (inotify) asks every read to revalidate a stale root.
	// Each coverage probe runs under the inventory lock, so it marks a caller's join point.
	joined := make(chan struct{}, 16) // Room for every probe; only the cold-read joins are awaited.
	i.coverage = func(string) repochange.WatchCoverage {
		joined <- struct{}{}
		return repochange.WatchCoverage{Watching: true, Complete: true}
	}
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { _, err := i.Scan(ctx, []string{root}); first <- err }()
	<-joined
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	const waiters = 8
	var group sync.WaitGroup
	for range waiters {
		group.Go(func() {
			_, err := i.Scan(t.Context(), []string{root})
			if err != nil {
				t.Errorf("scan: %v", err)
			}
		})
	}
	for range waiters {
		<-joined
	}
	close(release)
	group.Wait()
	// A read after the shared walk lands is answered from the index it recorded.
	_, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "scan after cold read", err)
	if walks.Load() != 1 {
		t.Fatalf("cold discovery repeated %d times", walks.Load())
	}
}

func TestTrustReadRetainsEmptyExtensionFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".paintedwolf")
	testutil.FailErr(t, "create overlay", os.MkdirAll(dir, 0o700))
	testutil.FailErr(t, "write empty extensions", os.WriteFile(filepath.Join(dir, "extensions.yaml"), nil, 0o600))
	i := NewInventory()
	t.Cleanup(i.Close)
	manifest, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "scan empty extensions", err)
	for _, id := range []string{SurfaceExtensionConfig, SurfaceExtensionSuggestions} {
		surface, _ := manifest.Surface(id)
		if len(surface.Files) != 1 || surface.Files[0].Content != "" {
			t.Fatalf("empty file missing from %s: %+v", id, surface.Files)
		}
	}
}

func TestTrustReadRefusesIncompleteDirectoryDiscovery(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".paintedwolf")
	testutil.FailErr(t, "create overlay", os.MkdirAll(dir, 0o700))
	testutil.FailErr(t, "replace rules directory with file", os.WriteFile(filepath.Join(dir, "rules"), []byte("not a directory"), 0o600))
	i := NewInventory()
	t.Cleanup(i.Close)
	if _, err := i.Scan(t.Context(), []string{root}); err == nil {
		t.Fatal("invalid configuration directory produced a complete snapshot")
	}
}

func TestTrustReadRefusesEscapingLinkAndOversizedConfiguration(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "private.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outside, []byte("outside"), 0o600))
	overlay := filepath.Join(root, ".paintedwolf")
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
	target := filepath.Join(overlay, "approvals.yaml")
	testutil.FailErr(t, "link outside configuration", os.Symlink(outside, target))
	inventory := NewInventory()
	t.Cleanup(inventory.Close)
	if _, err := inventory.Scan(t.Context(), []string{root}); err == nil {
		t.Fatal("escaping link was accepted as reviewable configuration")
	}
	testutil.FailErr(t, "remove link", os.Remove(target))
	testutil.FailErr(t, "write oversized configuration", os.WriteFile(target, make([]byte, maxTrustFileBytes+1), 0o600))
	if _, err := inventory.Scan(t.Context(), []string{root}); err == nil {
		t.Fatal("oversized configuration was silently omitted")
	}
}

func TestInventoryCloseDrainsDiscovery(t *testing.T) {
	i := NewInventory()
	t.Cleanup(i.Close)
	started := make(chan bool, 1)
	walkDone := make(chan struct{})
	i.walk = func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		defer close(walkDone)
		_, deadline := ctx.Deadline()
		started <- deadline
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan error, 1)
	root := t.TempDir()
	go func() { _, err := i.Scan(t.Context(), []string{root}); done <- err }()
	if <-started {
		t.Error("discovery has a fixed lifetime that excludes slower repositories")
	}
	i.Close()
	select {
	case <-walkDone:
	default:
		t.Error("inventory closed before discovery stopped")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("close discovery: %v", err)
	}
	if _, err := i.Scan(t.Context(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("scan after close: %v", err)
	}
}

// A burst wider than the dirty set holds is re-read by the directory that
// contains it, not by walking the whole root again.
func TestInventoryFoldsAWideBurstIntoItsDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonical root", err)
	i := NewInventory()
	t.Cleanup(i.Close)
	var mu sync.Mutex
	var walked []string
	i.walk = func(ctx context.Context, dir string) ([]governance.ResolvedAgentsMD, error) {
		mu.Lock()
		walked = append(walked, dir)
		mu.Unlock()
		return governance.ListIndex(ctx, dir)
	}
	testutil.FailErr(t, "write root guidance", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root"), 0o600))
	startInventoryWatch(t, root)
	_, err = i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "cold scan", err)

	burst := filepath.Join(root, "pkg", "gen")
	testutil.FailErr(t, "mkdir burst", os.MkdirAll(filepath.Join(burst, "out"), 0o755))
	testutil.FailErr(t, "write nested guidance", os.WriteFile(filepath.Join(burst, "AGENTS.md"), []byte("nested"), 0o600))
	paths := make([]string, 0, inventoryPaths+100)
	for n := range inventoryPaths + 100 {
		paths = append(paths, filepath.Join("pkg", "gen", "out", fmt.Sprintf("file-%04d.go", n)))
	}
	paths = append(paths, filepath.Join("pkg", "gen", "AGENTS.md"))
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: paths})
	manifest, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "scan after burst", err)
	surface, _ := manifest.Surface(SurfaceAgentsMD)
	if surface.Count != 2 {
		t.Fatalf("guidance found = %d, want the burst's new file too", surface.Count)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(walked) != 2 || walked[0] != root || walked[1] == root {
		t.Fatalf("walks = %v, want the cold walk and one walk below the root", walked)
	}
}

func startInventoryWatch(t *testing.T, root string) {
	t.Helper()
	repochange.EnsureRoot(t.Context(), root)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	// The native watcher publishes a full-root resync before coverage becomes complete.
	testutil.WaitFor(t, "initial inventory watch resync", func() bool {
		return repochange.Coverage(root).Complete
	})
}

func TestInventoryDropsDirtyPathsWhenFullWalkIsRequired(t *testing.T) {
	root := t.TempDir()
	i := NewInventory()
	t.Cleanup(i.Close)
	entry := &inventoryRoot{dirty: make(map[string]struct{})}
	i.roots[root] = entry
	paths := make([]string, inventoryPaths+1)
	for n := range paths {
		paths[n] = fmt.Sprintf("file-%d.go", n)
	}
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: paths})
	if !entry.full || len(entry.dirty) != 0 {
		t.Fatalf("unfoldable burst retained %d paths, full=%v", len(entry.dirty), entry.full)
	}
	i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"later.go"}})
	if len(entry.dirty) != 0 {
		t.Fatal("pending full walk accumulated more paths")
	}
}

func TestInventoryCoverageDeniedCoalescesUntilPermissionChanges(t *testing.T) {
	root := t.TempDir()
	hidden := filepath.Join(root, "private-trust-fixture")
	if err := os.Mkdir(hidden, 0); err != nil {
		testutil.FailErr(t, "os.Mkdir failed", err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0700) })
	if _, err := os.ReadDir(hidden); !errors.Is(err, os.ErrPermission) {
		t.Skip("test identity can read mode-zero directories")
	}
	i := NewInventory()
	t.Cleanup(i.Close)
	var scans atomic.Int32
	i.walk = func(ctx context.Context, path string) ([]governance.ResolvedAgentsMD, error) {
		scans.Add(1)
		_, err := os.ReadDir(filepath.Join(path, "private-trust-fixture"))
		return nil, err
	}
	for n := 0; n < 17; n++ {
		var err error
		if n < 15 {
			_, err = i.ScanRecent(t.Context(), []string{root}, time.Minute)
		} else {
			_, err = i.Scan(t.Context(), []string{root})
		}
		var denied *projectroot.CoverageDenied
		if !errors.As(err, &denied) || strings.Contains(err.Error(), "private-trust-fixture") {
			t.Fatalf("trust read %d = %v", n, err)
		}
	}
	if scans.Load() != 1 {
		t.Fatalf("17 unavailable reads performed %d scans", scans.Load())
	}
	if err := os.Chmod(hidden, 0700); err != nil {
		testutil.FailErr(t, "os.Chmod failed", err)
	}
	if _, err := i.Scan(t.Context(), []string{root}); err != nil {
		testutil.FailErr(t, "i.Scan failed", err)
	}
	if scans.Load() != 2 {
		t.Fatalf("restoration performed %d total scans", scans.Load())
	}
}

// Readers joined to an incremental refresh that a full invalidation replaces
// receive the replacement's index, not the cancellation of the replaced walk.
func TestInventoryReadersJoinReplacementAfterFullInvalidation(t *testing.T) {
	for name, invalidation := range map[string]repochange.Event{
		"head moved":       {Kind: repochange.HeadMoved},
		"pathless changes": {Kind: repochange.WorktreeChanged},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "canonical root", err)
			sub := filepath.Join(root, "sub")
			testutil.FailErr(t, "mkdir", os.MkdirAll(sub, 0o755))
			testutil.FailErr(t, "write root guidance", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root"), 0o600))
			i := NewInventory()
			t.Cleanup(i.Close)
			entered := make(chan struct{})
			var fullWalks atomic.Int32
			i.walk = func(ctx context.Context, dir string) ([]governance.ResolvedAgentsMD, error) {
				if dir == sub {
					close(entered)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				fullWalks.Add(1)
				return governance.ListIndex(ctx, dir)
			}
			_, err = i.Scan(t.Context(), []string{root})
			testutil.FailErr(t, "cold scan", err)

			i.changed(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"sub"}})
			const readers = 4
			results := make(chan error, readers)
			counts := make(chan int, readers)
			scan := func(ctx context.Context) {
				m, err := i.Scan(ctx, []string{root})
				found, _ := m.Surface(SurfaceAgentsMD)
				counts <- found.Count
				results <- err
			}
			go scan(t.Context())
			testutil.AwaitClosed(t, "incremental walk entered", entered)
			for range readers - 1 {
				go scan(t.Context())
			}
			ownCtx, cancelOwn := context.WithCancel(t.Context())
			ownDone := make(chan error, 1)
			go func() { _, err := i.Scan(ownCtx, []string{root}); ownDone <- err }()
			cancelOwn()
			if err := <-ownDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("reader with a cancelled context = %v, want its own cancellation", err)
			}

			testutil.FailErr(t, "write moved guidance", os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("moved"), 0o600))
			invalidation.ProjectDir = root
			i.changed(t.Context(), invalidation)
			for range readers {
				if err := <-results; err != nil {
					t.Fatalf("joined reader after invalidation: %v", err)
				}
				if got := <-counts; got != 2 {
					t.Fatalf("joined reader saw %d guidance files, want the full walk's 2", got)
				}
			}
			if got := fullWalks.Load(); got != 2 {
				t.Fatalf("full walks = %d, want the cold walk and one replacement", got)
			}
		})
	}
}
