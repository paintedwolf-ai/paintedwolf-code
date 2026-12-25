package sourcecatalog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Declaration files outlive the engine, so the maintenance pass finds the ones
// whose attached root is gone without a store in memory that names them.
func TestDeclarationFilesGoWithTheirAttachedRoot(t *testing.T) {
	ctx := t.Context()
	kept, gone, open := Root{ID: "kept", Path: t.TempDir()}, Root{ID: "gone", Path: t.TempDir()}, Root{ID: "open", Path: t.TempDir()}
	below := func(root Root) Root {
		return Root{ID: root.ID + "/sub", Path: filepath.Join(root.Path, "sub"), Within: root.Path}
	}
	roots := []Root{kept, below(kept), gone, below(gone), open}
	fill := func(c *Catalog, root Root) string {
		t.Helper()
		_, err := c.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p", Root: root, Extractor: &stubDeclExtractor{version: "v1"}})
		testutil.FailErr(t, "fill "+root.ID, err)
		store, err := c.Trees.declarationStoreFor("p", root)
		testutil.FailErr(t, "find store of "+root.ID, err)
		return store.File()
	}
	first := treeTestCatalog(t)
	files := map[string]string{}
	for _, root := range roots {
		testutil.FailErr(t, "create "+root.ID, os.MkdirAll(root.Path, 0o700))
		writeTreeTestFile(t, root.Path, "a.go", "package a")
		files[root.ID] = fill(first, root)
	}
	testutil.FailErr(t, "stop the first engine", first.Drain(ctx))
	dir := filepath.Dir(files[kept.ID])
	stored := func() (ids []string) {
		for id, file := range files {
			if _, err := os.Stat(file); err == nil {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}

	second := New()
	second.Trees.treeDir = first.Trees.treeDir
	t.Cleanup(func() { testutil.FailErr(t, "stop the second engine", second.Drain(ctx)) })
	_ = fill(second, open)
	testutil.FailErr(t, "detach", second.Trees.ReleaseTreeRoot(ctx, gone.Path))

	if os.Geteuid() != 0 {
		testutil.FailErr(t, "close the folder", os.Chmod(dir, 0o500))
		_, err := second.Trees.ReconcileTreeStores(ctx, []string{kept.Path})
		testutil.FailErr(t, "open the folder", os.Chmod(dir, 0o700))
		if err == nil || len(stored()) != len(roots) {
			t.Fatalf("closed folder: stored %v, err %v", stored(), err)
		}
	}
	removed, err := second.Trees.ReconcileTreeStores(ctx, []string{kept.Path})
	testutil.FailErr(t, "reconcile", err)
	if got := stored(); removed != 2 || !slices.Equal(got, []string{"kept", "kept/sub", "open"}) {
		t.Fatalf("removed %d, stored %v", removed, got)
	}

	sidecar := files[gone.ID] + "-wal"
	testutil.FailErr(t, "leave a sidecar", os.WriteFile(sidecar, []byte("rows"), 0o600))
	_, err = second.Trees.ReconcileTreeStores(ctx, []string{kept.Path})
	testutil.FailErr(t, "reconcile again", err)
	if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
		t.Fatalf("a sidecar without its database stayed: %v", err)
	}
}
