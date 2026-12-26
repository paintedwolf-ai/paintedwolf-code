package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestPrivateGitUsesHostObjectSources(t *testing.T) {
	for _, mode := range []string{"adopt", "repair"} {
		t.Run(mode, func(t *testing.T) {
			project, other, backing := t.TempDir(), t.TempDir(), t.TempDir()
			for _, dir := range []string{project, other} {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "draft"), []byte(dir), 0o600))
				gittest.InitCommit(t, dir, "initial")
			}
			oid := strings.TrimSpace(gittest.Run(t, other, "rev-parse", "HEAD:draft"))
			mgr := newTestManager(t, backing)
			const id = "source-check"
			var gitDir string
			if mode == "repair" {
				core := newMountedViewWithManager(t, mgr, id, project)
				_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
				testutil.FailErr(t, "open repository", err)
				gitDir, err = readyPrivateGitDir(mgr, id, ".")
				testutil.FailErr(t, "find private repository", err)
				testutil.FailErr(t, "lose repository record", os.Remove(durableRepoStatePath(mgr, id, ".")))
			} else {
				tree := t.TempDir()
				testutil.FailErr(t, "write worker change", os.WriteFile(filepath.Join(tree, "draft"), []byte("worker change"), 0o600))
				gittest.InitCommit(t, tree, "worker")
				gitDir = filepath.Join(tree, ".git")
			}
			objects := filepath.Join(other, ".git", "objects")
			alt := filepath.Join(gitDir, "objects", "info", "alternates")
			testutil.FailErr(t, "create metadata directory", os.MkdirAll(filepath.Dir(alt), 0o700))
			testutil.FailErr(t, "change private metadata", os.WriteFile(alt, []byte(objects+"\n"), 0o600))
			if mode == "repair" {
				mgr = newTestManager(t, backing)
				core := newMountedViewWithManager(t, mgr, id, project)
				_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
				testutil.FailErr(t, "repair repository", err)
			} else {
				testutil.FailErr(t, "adopt", mgr.AdoptMaterializedView(t.Context(), MaterializedViewBinding{
					ViewID: id, WorkerID: id, TrunkDir: project, WorktreeDir: filepath.Dir(gitDir),
					Installed: []MaterializedRepoAt{{RepoRel: "."}},
				}))
				t.Cleanup(func() { _ = mgr.ReleaseView(id) })
			}
			if objectExistsInObjectsDir(mgr.Store().ObjectsDir(), oid) {
				t.Error("unrelated object entered retained storage")
			}
			if raw, err := os.ReadFile(alt); err != nil || string(raw) != mgr.Store().ObjectsDir()+"\n" {
				t.Fatalf("private source = %q, %v", raw, err)
			}
			want := "worker change"
			if mode == "repair" {
				want = project
			}
			if got := gittest.Run(t, filepath.Dir(gitDir), "show", "HEAD:draft"); got != want {
				t.Fatalf("worker content = %q, want %q", got, want)
			}
		})
	}
}

func fixtureSources(t *testing.T, dir string) ObjectSources {
	t.Helper()
	info, exists, err := statVerifiedObjectDir(dir)
	testutil.FailErr(t, "verify fixture", err)
	if !exists {
		t.Fatalf("missing fixture %s", dir)
	}
	return ObjectSources{{path: dir, info: info}}
}

func TestProjectObjectChainChecksEachStore(t *testing.T) {
	base := canonicalCleanPath(t.TempDir())
	project := filepath.Join(base, "project")
	first := filepath.Join(base, "first")
	last := filepath.Join(base, "last\nquoted")
	for _, dir := range []string{project, first, last} {
		testutil.FailErr(t, "make repository", os.MkdirAll(dir, 0o700))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "content"), []byte(dir), 0o600))
		gittest.InitCommit(t, dir, "start")
	}
	obj := func(dir string) string { return filepath.Join(dir, ".git", "objects") }
	set := func(repo, target string) {
		t.Helper()
		testutil.FailErr(t, "bind object store", gitrepo.WriteAlternates(filepath.Join(repo, ".git"), 0o600, obj(target)))
	}
	set(project, first)
	set(first, last)
	set(last, project)
	if _, err := resolveSourceRepoLayout(project, ".", []string{first}, nil); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("ungranted second alternate = %v", err)
	}
	if _, err := resolveSourceRepoLayout(project, ".", []string{base}, []string{last}); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("forbidden second alternate = %v", err)
	}
	layout, err := resolveSourceRepoLayout(project, ".", []string{base}, nil)
	testutil.FailErr(t, "inspect authorized cycle", err)
	if len(layout.authorizedObjects) != 3 {
		t.Fatalf("discovered stores = %v", layout.authorizedObjects.Paths())
	}
	oid := strings.TrimSpace(gittest.Run(t, last, "rev-parse", "HEAD"))
	store, err := NewRetainedObjectStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	_, _, err = store.ImportRepositoryObjects(t.Context(), layout.authorizedObjects, []string{oid})
	testutil.FailErr(t, "retain alternate commit", err)
	if got := gittest.Run(t, project, "show", oid+":content"); got != last {
		t.Fatalf("Git read %q instead of %q", got, last)
	}
}
