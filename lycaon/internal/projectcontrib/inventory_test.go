package projectcontrib

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func writeGuidance(t *testing.T, root, rel, text string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
	testutil.FailErr(t, "write guidance", os.WriteFile(file, []byte(text), 0o600))
}

func guidancePaths(m Manifest) []string {
	found, _ := m.Surface(SurfaceAgentsMD)
	var out []string
	for _, file := range found.Files {
		out = append(out, file.Path)
	}
	slices.Sort(out)
	return out
}

// Every scan finds the instruction files that are on disk when it is asked.
// No event reaches the inventory at all.
func TestInventoryFindsEveryChangeOnDisk(t *testing.T) {
	root := t.TempDir()
	i := NewInventory()
	t.Cleanup(i.Close)
	expect := func(change string, want ...string) {
		t.Helper()
		manifest, err := i.Scan(t.Context(), []string{root})
		testutil.FailErr(t, "scan after "+change, err)
		if got := guidancePaths(manifest); !slices.Equal(got, want) {
			t.Fatalf("instruction files after %s = %v, want %v", change, got, want)
		}
	}
	writeGuidance(t, root, "AGENTS.md", "root")
	writeGuidance(t, root, "pkg/AGENTS.md", "pkg")
	writeGuidance(t, root, "node_modules/lib/AGENTS.md", "omitted")
	expect("the first read", "AGENTS.md", "pkg/AGENTS.md")
	writeGuidance(t, root, "pkg/new/deep/AGENTS.md", "deep")
	expect("a new folder", "AGENTS.md", "pkg/AGENTS.md", "pkg/new/deep/AGENTS.md")
	testutil.FailErr(t, "rename folder", os.Rename(filepath.Join(root, "pkg/new"), filepath.Join(root, "moved")))
	expect("a move", "AGENTS.md", "moved/deep/AGENTS.md", "pkg/AGENTS.md")
	outside := t.TempDir()
	writeGuidance(t, outside, "deep/AGENTS.md", "outside")
	testutil.FailErr(t, "delete folder", os.RemoveAll(filepath.Join(root, "moved")))
	testutil.FailErr(t, "link in its place", os.Symlink(outside, filepath.Join(root, "moved")))
	expect("a link replaced a folder", "AGENTS.md", "pkg/AGENTS.md")
	testutil.FailErr(t, "delete file", os.Remove(filepath.Join(root, "pkg/AGENTS.md")))
	expect("a deletion", "AGENTS.md")
	testutil.FailErr(t, "remove root file", os.Remove(filepath.Join(root, "AGENTS.md")))
	writeGuidance(t, root, "AGENTS.md/AGENTS.md", "nested")
	expect("a folder replaced a file", "AGENTS.md/AGENTS.md")
	testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(root, "AGENTS.md")))
	writeGuidance(t, root, "AGENTS.md", "restored")
	expect("a file replaced a folder", "AGENTS.md")

	// Editing an existing guidance file without changing path membership must
	// expose the updated bytes on the same Inventory instance.
	beforeManifest, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "scan before in-place edit", err)
	beforeSurf, _ := beforeManifest.Surface(SurfaceAgentsMD)
	if len(beforeSurf.Files) != 1 || string(beforeSurf.Files[0].Content) != "restored" {
		t.Fatalf("before in-place edit files = %+v, want [restored]", beforeSurf.Files)
	}
	beforeHash := beforeSurf.Files[0].SHA256

	const updatedText = "restored\nupdated bytes\n"
	writeGuidance(t, root, "AGENTS.md", updatedText)
	afterManifest, err := i.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "scan after in-place edit", err)
	if got := guidancePaths(afterManifest); !slices.Equal(got, []string{"AGENTS.md"}) {
		t.Fatalf("instruction files after in-place edit = %v, want [AGENTS.md]", got)
	}
	afterSurf, _ := afterManifest.Surface(SurfaceAgentsMD)
	if len(afterSurf.Files) != 1 || string(afterSurf.Files[0].Content) != updatedText || afterSurf.Files[0].SHA256 == beforeHash {
		t.Fatalf("in-place edit bytes not refreshed: got content=%q sha=%q (before %q)",
			string(afterSurf.Files[0].Content), afterSurf.Files[0].SHA256, beforeHash)
	}
	if len(afterSurf.Items) != 1 || afterSurf.Items[0].Lines != 2 {
		t.Fatalf("in-place edit line count = %+v, want 2 lines", afterSurf.Items)
	}
}

// Once the folders have settled, a scan lists none of them, and a change makes
// it list only the folder that holds it.
func TestInventoryListsOnlyChangedFolders(t *testing.T) {
	root := t.TempDir()
	i := NewInventory()
	t.Cleanup(i.Close)
	var listed atomic.Int32
	i.list = func(folder *os.File) ([]fs.DirEntry, error) {
		listed.Add(1)
		return listFolder(folder)
	}
	lists := func() int32 {
		t.Helper()
		before := listed.Load()
		_, err := i.Scan(t.Context(), []string{root})
		testutil.FailErr(t, "scan", err)
		return listed.Load() - before
	}
	writeGuidance(t, root, "AGENTS.md", "root")
	writeGuidance(t, root, "a/b/AGENTS.md", "nested")
	if got := lists(); got != 3 {
		t.Fatalf("first scan listed %d folders, want 3", got)
	}
	settled := func() bool { return lists() == 0 }
	testutil.WaitFor(t, "the clock passes the last change", settled)
	writeGuidance(t, root, "a/b/other.txt", "text")
	if got := lists(); got != 1 {
		t.Fatalf("scan after one folder changed listed %d folders, want 1", got)
	}
}

func TestInventoryServesRecentIndexToStatusReads(t *testing.T) {
	root := t.TempDir()
	i := NewInventory()
	t.Cleanup(i.Close)
	clock := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	i.now = func() time.Time { return clock }
	count := func(m Manifest, err error) int {
		t.Helper()
		testutil.FailErr(t, "read inventory", err)
		return len(guidancePaths(m))
	}
	writeGuidance(t, root, "AGENTS.md", "root")
	if got := count(i.ScanRecent(t.Context(), []string{root}, time.Minute)); got != 1 {
		t.Fatalf("cold status read found %d files, want 1", got)
	}
	writeGuidance(t, root, "new/AGENTS.md", "nested")
	clock = clock.Add(30 * time.Second)
	if got := count(i.ScanRecent(t.Context(), []string{root}, time.Minute)); got != 1 {
		t.Fatalf("status read within the window found %d files, want the recent 1", got)
	}
	clock = clock.Add(31 * time.Second)
	if got := count(i.ScanRecent(t.Context(), []string{root}, time.Minute)); got != 2 {
		t.Fatalf("status read after window expiry found %d files, want revalidated 2", got)
	}
	writeGuidance(t, root, "newer/AGENTS.md", "fresh")
	if got := count(i.Scan(t.Context(), []string{root})); got != 3 {
		t.Fatalf("scan found %d files, want 3", got)
	}
}

func TestInventorySharesCanonicalRoots(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "linked-root")
	testutil.FailErr(t, "link root", os.Symlink(root, alias))
	i := NewInventory()
	t.Cleanup(i.Close)
	for _, path := range []string{root, alias} {
		_, err := i.Scan(t.Context(), []string{path})
		testutil.FailErr(t, "scan root", err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.roots) != 1 {
		t.Fatalf("one folder has %d inventories", len(i.roots))
	}
}

// A reader may share only a comparison that began after it asked: one already
// under way may have passed a folder before it changed.
func TestInventoryReaderDoesNotJoinAnEarlierComparison(t *testing.T) {
	root := t.TempDir()
	i := NewInventory()
	t.Cleanup(i.Close)
	entered, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	i.list = func(folder *os.File) ([]fs.DirEntry, error) {
		entries, err := listFolder(folder)
		if once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return entries, err
	}
	canceled, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { _, err := i.Scan(canceled, []string{root}); first <- err }()
	testutil.AwaitClosed(t, "the first comparison has listed the folder", entered)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reader = %v", err)
	}
	writeGuidance(t, root, "AGENTS.md", "added after the listing")
	type result struct {
		manifest Manifest
		err      error
	}
	second := make(chan result, 1)
	go func() {
		manifest, err := i.Scan(t.Context(), []string{root})
		second <- result{manifest, err}
	}()
	testutil.WaitFor(t, "the second reader has asked", func() bool {
		i.mu.Lock()
		defer i.mu.Unlock()
		return i.order == 3
	})
	close(release)
	got := <-second
	testutil.FailErr(t, "second scan", got.err)
	if paths := guidancePaths(got.manifest); len(paths) != 1 {
		t.Fatalf("second reader found %v, want the file written before it asked", paths)
	}
}

func TestInventoryCloseDrainsDiscovery(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "sub"), 0o755))
	i := NewInventory()
	started, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	i.list = func(folder *os.File) ([]fs.DirEntry, error) {
		close(started)
		<-release
		return listFolder(folder)
	}
	done := make(chan error, 1)
	go func() { _, err := i.Scan(t.Context(), []string{root}); done <- err }()
	testutil.AwaitClosed(t, "discovery started", started)
	go func() { i.Close(); close(stopped) }()
	testutil.AwaitClosed(t, "close canceled discovery", i.ctx.Done())
	select {
	case <-stopped:
		t.Error("inventory closed before discovery stopped")
	default:
	}
	close(release)
	testutil.AwaitClosed(t, "inventory closed", stopped)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("close discovery: %v", err)
	}
	if _, err := i.Scan(t.Context(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("scan after close: %v", err)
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

func TestInventoryCoverageDeniedCoalescesUntilPermissionChanges(t *testing.T) {
	root := t.TempDir()
	rootPath := fspath.CanonicalPath(root)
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
	i.list = func(folder *os.File) ([]fs.DirEntry, error) {
		if folder.Name() == rootPath {
			scans.Add(1)
		}
		return listFolder(folder)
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
