package sourcecatalog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSummaryReaderLeftOutListsHeldBoundaryEntries(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(dir, "sub", "secret"), 0o755))
	testutil.FailErr(t, "mkdir other", os.MkdirAll(filepath.Join(dir, "other", "held"), 0o755))
	testutil.FailErr(t, "write plain", os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("ok\n"), 0o644))
	testutil.FailErr(t, "write sub secret", os.WriteFile(filepath.Join(dir, "sub", "secret", "key.txt"), []byte("k\n"), 0o600))
	testutil.FailErr(t, "write other held", os.WriteFile(filepath.Join(dir, "other", "held", "token.txt"), []byte("t\n"), 0o600))

	c := treeTestCatalog(t)
	scope := TreeScope{
		Key: "held-scope",
		Held: func(rel string) bool {
			return rel == "sub/secret" || rel == "other/held"
		},
	}
	r := readySummary(t, c, Root{ID: "r1", Path: dir}, scope)

	allLeft, err := r.LeftOut(t.Context(), ".")
	testutil.FailErr(t, "LeftOut(.)", err)
	if !slices.Contains(allLeft, "sub/secret") || !slices.Contains(allLeft, "other/held") {
		t.Fatalf("LeftOut(.) = %v, want sub/secret and other/held", allLeft)
	}

	subLeft, err := r.LeftOut(t.Context(), "sub")
	testutil.FailErr(t, "LeftOut(sub)", err)
	if len(subLeft) != 1 || subLeft[0] != "sub/secret" {
		t.Fatalf("LeftOut(sub) = %v, want [sub/secret]", subLeft)
	}
}
