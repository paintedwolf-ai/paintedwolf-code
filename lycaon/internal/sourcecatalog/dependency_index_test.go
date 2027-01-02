package sourcecatalog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDependencyIndexIsFreshPrivateAndRemovedOnClose(t *testing.T) {
	catalog, root := indexFixture(t)
	catalog.SetScopes(testScopes{plane: sourcescope.Plane{BoundaryDirectories: []string{"node_modules"}, NestedCheckouts: true}})
	writeIndexFile(t, root.Path, "node_modules/other/unselected.go", "package other")
	writeIndexFile(t, root.Path, "main.go", "package main")
	writeIndexFile(t, root.Path, "node_modules/pkg/dependency.go", "package dependency")
	eager := waitIndex(t, catalog, root)
	if paths := indexedPaths(t, eager, FileScope{}); slices.Contains(paths, "node_modules/pkg/dependency.go") {
		t.Fatalf("eager index expanded dependencies: %v", paths)
	}
	selected, err := catalog.Trees.OpenDependencyIndex(t.Context(), "p", root, "node_modules/pkg/dependency.go")
	testutil.FailErr(t, "open selected dependency file", err)
	if paths := indexedPaths(t, selected, FileScope{}); !slices.Equal(paths, []string{"node_modules/pkg/dependency.go"}) {
		t.Fatalf("selected dependency index broadened scope: %v", paths)
	}
	testutil.FailErr(t, "close selected dependency index", selected.Close())
	if _, err := catalog.Trees.OpenDependencyIndex(t.Context(), "p", root, "../outside"); !os.IsPermission(err) {
		t.Fatalf("escaped selection admitted: %v", err)
	}
	reader, err := catalog.Trees.OpenDependencyIndex(t.Context(), "p", root)
	testutil.FailErr(t, "open private dependency index", err)
	privateDir := filepath.Dir(reader.store.file)
	if paths := indexedPaths(t, reader, FileScope{}); !slices.Contains(paths, "node_modules/pkg/dependency.go") {
		t.Fatalf("private index missed dependency: %v", paths)
	}
	testutil.FailErr(t, "close private index", reader.Close())
	if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
		t.Fatalf("private index survives close: %v", err)
	}
	writeIndexFile(t, root.Path, "node_modules/pkg/later.go", "package later")
	next, err := catalog.Trees.OpenDependencyIndex(t.Context(), "p", root)
	testutil.FailErr(t, "open fresh dependency index", err)
	defer func() { testutil.FailErr(t, "close fresh dependency index", next.Close()) }()
	if paths := indexedPaths(t, next, FileScope{}); !slices.Contains(paths, "node_modules/pkg/later.go") {
		t.Fatalf("request reused stale dependency index: %v", paths)
	}
	if paths := indexedPaths(t, eager, FileScope{}); slices.Contains(paths, "node_modules/pkg/later.go") {
		t.Fatalf("dependency request modified eager index: %v", paths)
	}
}
