package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// The private copy reads the source's index as the source does, whatever index layout the source keeps.
func TestPrivateGitStatusMatchesSourceIndexLayouts(t *testing.T) {
	t.Parallel()
	layouts := map[string][][]string{
		"sparse checkout in cone mode": {{"sparse-checkout", "set", "--cone", "in"}},
		"sparse index":                 {{"sparse-checkout", "set", "--cone", "--sparse-index", "in"}},
		"split index":                  {{"config", "core.splitIndex", "true"}, {"update-index", "--split-index"}},
	}
	for name, setup := range layouts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			trunk := filepath.Join(tmp, "trunk")
			for rel, body := range map[string]string{"top.txt": "1\n", "in/a/f.txt": "2\n", "out/b/g.txt": "3\n", "out/h.txt": "4\n"} {
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(filepath.Join(trunk, rel)), 0o755))
				testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(trunk, rel), []byte(body), 0o644))
			}
			gittest.Init(t, trunk)
			gittest.CommitAll(t, trunk, "initial")
			for _, args := range setup {
				gittest.Run(t, trunk, args...)
			}
			testutil.FailErr(t, "stage top.txt", os.WriteFile(filepath.Join(trunk, "top.txt"), []byte("staged\n"), 0o644))
			gittest.Run(t, trunk, "add", "top.txt")
			testutil.FailErr(t, "edit in/a/f.txt", os.WriteFile(filepath.Join(trunk, "in/a/f.txt"), []byte("unstaged\n"), 0o644))
			status := []string{"status", "--porcelain=v1", "--untracked-files=no"}
			want := gittest.Run(t, trunk, status...)
			if want == "" {
				t.Fatal("source status is empty")
			}

			mgr := newTestManager(t, tmp)
			newMountedViewWithManager(t, mgr, "view-layout", trunk)
			got, err := NewGitExecutor(mgr, "view-layout").Run(t.Context(), ".", status...)
			testutil.FailErr(t, "private git status", err)
			if got != want {
				t.Fatalf("private status\n%s\nsource status\n%s", got, want)
			}
		})
	}
}

// A new repository may have no index. An unavailable index must not be confused
// with that empty state or installed without the shared files it depends on.
func TestCopyIndexRequiresCompleteRegularFiles(t *testing.T) {
	source, stage := t.TempDir(), t.TempDir()
	open := func(dir string) *os.Root {
		root, err := os.OpenRoot(dir)
		testutil.FailErr(t, "open root", err)
		t.Cleanup(func() { _ = root.Close() })
		return root
	}
	from, to := open(source), open(stage)
	copyIndex := func() error {
		_, err := StageCopiedMetadata(t.Context(), from, from, to)
		return err
	}
	testutil.FailErr(t, "copy unborn index", copyIndex())
	index := filepath.Join(stage, "index")
	noIndex := func() {
		t.Helper()
		if _, err := os.Stat(index); !os.IsNotExist(err) {
			t.Fatalf("expected no staged index, got %v", err)
		}
	}
	noIndex()
	lock := filepath.Join(source, "index.lock")
	testutil.FailErr(t, "begin index write", os.WriteFile(lock, []byte("pending"), 0o600))
	if err := copyIndex(); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("locked index: %v", err)
	}
	noIndex()
	testutil.FailErr(t, "install index", os.Rename(lock, filepath.Join(source, "index")))
	shared := filepath.Join(source, "sharedindex.bad")
	testutil.FailErr(t, "make unreadable shared index", os.Mkdir(shared, 0o700))
	if err := copyIndex(); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("invalid shared index: %v", err)
	}
	noIndex()
	testutil.FailErr(t, "remove invalid shared index", os.Remove(shared))
	testutil.FailErr(t, "make invalid index destination", os.Mkdir(index, 0o700))
	if err := copyIndex(); err == nil {
		t.Fatal("copy accepted an unwritable destination index")
	}
}
