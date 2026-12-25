package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/denialprobe"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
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
			w.requireOrdinaryGitWorks()
			w.requireOtherRepositoriesClosed()
		})
	}
}

// A worker on several folders of its project goes on in each of their repositories after its own
// folder was rebuilt, as it did before.
func TestARebuiltWorkerCommitsInEveryFolderOfItsProject(t *testing.T) {
	for _, kind := range []string{"materialized", "mounted"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorkerFolder(t, kind == "mounted", "first", "second")
			folders := make([]string, 0, 2)
			for _, id := range []string{"first", "second"} {
				dir, err := projectroot.BranchDirForID(id)
				testutil.FailErr(t, "name the folder of "+id, err)
				folders = append(folders, filepath.Join(w.root, dir))
			}
			for _, dir := range folders {
				w.commitIn(dir, "before")
			}
			w.rebuild()
			for _, dir := range folders {
				w.commitIn(dir, "after")
				if got := w.run("git -C " + dir + " log --format=%s"); got != "after\nbefore\ninitial\n" {
					t.Fatalf("history of %s: %q", dir, got)
				}
			}
		})
	}
}

// commitIn commits one new file in the repository at dir and finds nothing left over.
func (w *workerFolder) commitIn(dir, subject string) {
	w.t.Helper()
	w.run("printf 'text\\n' > " + dir + "/" + subject + ".txt")
	if got := w.run("git -C " + dir + " status --porcelain"); got != "?? "+subject+".txt\n" {
		w.t.Fatalf("%s holds a change that Git does not show: %q", dir, got)
	}
	w.run("git -C " + dir + " add " + subject + ".txt")
	w.run("git -C " + dir + " commit -q -m " + subject + " -- " + subject + ".txt")
	if got := w.run("git -C " + dir + " status --porcelain"); got != "" {
		w.t.Fatalf("after the commit in %s: %q", dir, got)
	}
}

// requireOrdinaryGitWorks goes one round through the commands a worker uses besides add and commit.
func (w *workerFolder) requireOrdinaryGitWorks() {
	w.t.Helper()
	w.run(`printf 'set aside\n' > new.txt`)
	w.run(`git stash push -q`)
	if got := w.run(`cat new.txt; git stash list --format=%gd`); got != "second\nstash@{0}\n" {
		w.t.Fatalf("after setting a change aside: %q", got)
	}
	w.run(`git stash pop -q`)
	if got := w.run(`cat new.txt; git stash list`); got != "set aside\n" {
		w.t.Fatalf("after taking it back: %q", got)
	}
	w.run(`git commit -q -m third -- new.txt`)
	w.run(`git switch -q -c side HEAD~1`)
	w.run(`printf 'side\n' > side.txt`)
	w.run(`git add side.txt`)
	w.run(`git commit -q -m side -- side.txt`)
	w.run(`git rebase -q -`)
	if got := w.run(`git log --format=%s -4; cat new.txt side.txt; git status --porcelain`); got != "side\nthird\nsecond\nfirst\nset aside\nside\n" {
		w.t.Fatalf("after the rebase: %q", got)
	}
	if got := w.run(`git worktree list --porcelain | grep -c '^worktree '`); got != "1\n" {
		w.t.Fatalf("work trees: %q", got)
	}
	gittest.Run(w.t, w.root, "fsck", "--strict")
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

// When the host cannot take over what a worker's Git wrote, the worker learns that its command took
// effect and what to do, and the work is kept once a person has put the repository right.
func TestAWorkerLearnsThatItsObjectsWereNotKept(t *testing.T) {
	w := newWorkerFolder(t, false)
	deep := strings.Repeat("a/", 70) + "b"
	outcome, _ := w.program.RunToCompletion(t, "git switch -q -c "+deep)
	if outcome.Status == 0 || outcome.Refusal == nil || outcome.Refusal.Code != policycode.GitObjectsNotKept.String() {
		t.Fatalf("a branch the host cannot read: %+v refusal %+v", outcome, outcome.Refusal)
	}
	if head := strings.TrimSpace(gittest.Run(t, w.root, "rev-parse", "HEAD")); !strings.Contains(outcome.Refusal.Feedback, head) {
		t.Fatalf("the refusal does not name commit %s: %+v", head, outcome.Refusal)
	}
	if got := strings.TrimSpace(gittest.Run(t, w.root, "symbolic-ref", "--short", "HEAD")); got != deep {
		t.Fatalf("the worker is on branch %q, although the refusal says the command took effect", got)
	}
	// Commands that only read have nothing to hand over.
	w.run("git clean -n; git log --format=%s -1; git stash list")
	gittest.Run(t, w.root, "branch", "-m", "short")
	w.run("git switch -q -c next")
}
