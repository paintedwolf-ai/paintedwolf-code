package privategit

import (
	"os"
	"path/filepath"
	"testing"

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
