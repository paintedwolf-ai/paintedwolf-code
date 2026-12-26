package sourcecatalog

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A root whose discovery policy is on demand lists only what a reader opens:
// warming and awaiting navigation read nothing below it.
func TestOnDemandRootListsOnlyOpenedFolders(t *testing.T) {
	c := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain index discovery", c.Drain(context.Background())) })
	dir := t.TempDir()
	writeIndexFile(t, dir, "notes/a.txt", "a")
	writeIndexFile(t, dir, "deep/er/est/b.txt", "b")
	writeIndexFile(t, dir, "top.txt", "top")
	root := Root{ID: "location", Path: dir, OnDemand: true}

	testutil.FailErr(t, "warm navigation", c.Directories.WarmNavigation(t.Context(), "p", root))
	testutil.FailErr(t, "await navigation", c.Directories.AwaitNavigation(t.Context(), "p", root))
	nav, err := c.Directories.OpenNavigation(t.Context(), "p", root)
	testutil.FailErr(t, "open navigation", err)
	listed := nav.pages.directories.Len()
	nav.Close()
	if listed > 1 {
		t.Fatalf("an on-demand root listed %d directories before any was opened", listed)
	}
	top, err := c.Directories.ObserveDirectory(t.Context(), "p", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "open the root", err)
	if !top.Complete || top.Entries != 3 {
		t.Fatalf("opening the root listed %+v, want its three entries", top)
	}
	nested, err := c.Directories.ObserveDirectory(t.Context(), "p", root, "deep", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "open a folder", err)
	if !nested.Complete || nested.Entries != 1 {
		t.Fatalf("opening a folder listed %+v, want only its own entry", nested)
	}
}

// A root that lists one entry shows that entry alone, never its siblings.
func TestOnlyEntryRootHidesSiblings(t *testing.T) {
	c := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain index discovery", c.Drain(context.Background())) })
	dir := t.TempDir()
	writeIndexFile(t, dir, "config", "Host example")
	writeIndexFile(t, dir, "id_ed25519", "secret")
	root := Root{ID: "location", Path: dir, OnDemand: true, Only: "config"}

	top, err := c.Directories.ObserveDirectory(t.Context(), "p", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "open the root", err)
	if !top.Complete || top.Entries != 1 {
		t.Fatalf("a one-entry root listed %+v", top)
	}
	if rootKey("p", root) == rootKey("p", Root{ID: "location", Path: dir}) {
		t.Fatal("a one-entry root shares its listing with the whole folder")
	}
}

// A root's hidden entry is neither listed nor opened.
func TestHiddenEntryIsNeitherListedNorOpened(t *testing.T) {
	c := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain index discovery", c.Drain(context.Background())) })
	dir := t.TempDir()
	writeIndexFile(t, dir, "notes.md", "notes")
	writeIndexFile(t, dir, ".tmp/go-build/a.o", "object")
	root := Root{ID: "scratch", Path: dir, OnDemand: true, Hide: ".tmp"}

	top, err := c.Directories.ObserveDirectory(t.Context(), "p", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "open the root", err)
	if !top.Complete || top.Entries != 1 {
		t.Fatalf("a root hiding one entry listed %+v", top)
	}
	for _, path := range []string{".tmp/go-build", "./.tmp/go-build", "notes/../.tmp", "foo//bar"} {
		if _, err := c.Directories.ObserveDirectory(t.Context(), "p", root, path, DirectoryRead{Priority: backgroundwork.PriorityInteractive}); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("hidden or invalid folder %q returned %v", path, err)
		}
	}
	if rootKey("p", root) == rootKey("p", Root{ID: "scratch", Path: dir, OnDemand: true}) {
		t.Fatal("a root hiding an entry shares its listing with the whole folder")
	}
	store, err := c.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "open index store", err)
	var scanned []string
	err = scanStructure(t.Context(), openRootForScan(t, root), ".", structuralScanOptions{store: store}, func(d directoryDiscovery) error {
		for _, node := range d.nodes {
			scanned = append(scanned, node.path)
		}
		return nil
	})
	testutil.FailErr(t, "scan structure", err)
	if len(scanned) != 1 || scanned[0] != "notes.md" {
		t.Fatalf("structural scan emitted hidden entries: %+v", scanned)
	}
	writeIndexFile(t, dir, ".tmp /child", "visible")
	sibling, err := c.Directories.ObserveDirectory(t.Context(), "p", root, ".tmp ", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "open spaced sibling", err)
	if sibling.Path != ".tmp " || sibling.Entries != 1 {
		t.Fatalf("spaced sibling listed %+v", sibling)
	}
}
