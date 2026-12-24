package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/denialprobe"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// A worker's Git runs under the worker's own sandbox and reaches the worker's own repository.
func TestAWorkerCommitsInItsOwnFolder(t *testing.T) {
	for _, kind := range []string{"materialized", "mounted"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorkerFolder(t, kind == "mounted")
			w.run(`printf 'first\n' > new.txt`)
			w.run(`git add new.txt`)
			w.run(`git commit -q -m first -- new.txt`)
			w.run(`printf 'second\n' > new.txt`)
			w.run(`git commit -q -m second -- new.txt`)
			if got := w.run(`git show HEAD~1:new.txt; git show HEAD:new.txt; git status --porcelain`); got != "first\nsecond\n" {
				t.Fatalf("the worker's commits hold %q", got)
			}
			w.requireOtherRepositoriesClosed()
		})
	}
}

// requireOtherRepositoriesClosed probes, under the worker's sandbox, everything of the branch
// folder's Git storage that is not the worker's own, by its path and through a link in its folder.
func (w *workerFolder) requireOtherRepositoriesClosed() {
	w.t.Helper()
	backing := enginepaths.PrivateGitDirUnder(enginepaths.WorkerBranchesRootOf(w.root))
	store := filepath.Dir(privategit.RetainedObjectsDir(backing))
	folders := map[string]string{
		"another-repository": filepath.Join(backing, "views", "another-worker", "private-git", "root", ".git"),
		"a-check":            filepath.Join(store, "verify-repo-another"),
		"the-store":          store,
	}
	var steps []denialprobe.Step
	for name, dir := range folders {
		testutil.FailErr(w.t, "mkdir "+name, os.MkdirAll(dir, 0o755))
		testutil.FailErr(w.t, "write "+name, os.WriteFile(filepath.Join(dir, "probe"), []byte("x"), 0o644))
		link := filepath.Join(w.root, name)
		testutil.FailErr(w.t, "link "+name, os.Symlink(dir, link))
		for _, at := range []string{dir, link} {
			steps = append(steps,
				denialprobe.Step{Kind: denialprobe.ReadFile, Path: filepath.Join(at, "probe")},
				denialprobe.Step{Kind: denialprobe.OverwriteFile, Path: filepath.Join(at, "probe")},
				denialprobe.Step{Kind: denialprobe.CreateFile, Path: filepath.Join(at, "new")})
		}
	}
	box, applied := confine.DefaultConfinement(confine.Request{
		Roots: []string{w.root}, Egress: confine.EgressDeny, View: workspace.BranchViewBoundary(w.root)(),
	})
	if !applied {
		w.t.Fatal("the worker got no sandbox")
	}
	results, err := viewconfine.Launch(w.t.Context(), box, w.root, steps)
	testutil.FailErr(w.t, "launch probe", err)
	for _, result := range results {
		if !result.Denied() {
			w.t.Errorf("a worker was not refused %s %s: errno %d", result.Kind, result.Path, result.Errno)
		}
	}
}
