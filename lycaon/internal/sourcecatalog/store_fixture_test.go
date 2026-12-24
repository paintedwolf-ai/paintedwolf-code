package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func treeTestCatalog(t *testing.T) *Catalog {
	t.Helper()
	c := New()
	c.Literals.cache.versionOf = fixtureFileVersion
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain tree indexing", c.Drain(context.Background())) })
	return c
}

// readyIndex joins the file index until its discovery has covered the tree.
func readyIndex(t *testing.T, c *Catalog, root Root) *IndexReader {
	t.Helper()
	for {
		r, status, err := c.Trees.OpenIndex(t.Context(), "project", root, 5*time.Second)
		testutil.FailErr(t, "open file index", err)
		if r != nil && status.Complete {
			t.Cleanup(func() { _ = r.Close() })
			return r
		}
		_ = r.Close()
		if t.Context().Err() != nil {
			t.Fatalf("index status=%+v", status)
		}
	}
}

// projectIndex resolves the store that readyIndex reads.
func projectIndex(t *testing.T, c *Catalog, root Root) *indexStore {
	t.Helper()
	s, err := c.Trees.indexStore(t.Context(), "project", root)
	testutil.FailErr(t, "index store", err)
	return s
}

func indexedFileCount(t *testing.T, r *IndexReader) int {
	t.Helper()
	count, err := r.FileCount(t.Context(), FileScope{Audience: HumanAudience, IncludeHidden: true})
	testutil.FailErr(t, "count indexed files", err)
	return count
}

func writeTreeTestFile(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, rel)
	testutil.FailErr(t, "create parent", os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write source", os.WriteFile(abs, []byte(body), 0o644))
}
