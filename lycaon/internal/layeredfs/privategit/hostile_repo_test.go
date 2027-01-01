package privategit

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// hostileRepo is a worker's own repository with one commit of its own, and a repository beside it
// that the worker must not get into the store.
type hostileRepo struct {
	t      *testing.T
	mgr    *Manager
	viewID string
	trunk  string
	git    string
	head   string
	secret string
	// secretHead is a commit only secret holds.
	secretHead string
	marker     string
}

func newHostileRepo(t *testing.T) *hostileRepo {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	h := &hostileRepo{t: t, viewID: "view-hostile", trunk: filepath.Join(tmp, "trunk"), secret: filepath.Join(tmp, "secret"), marker: filepath.Join(tmp, "ran")}
	for dir, content := range map[string]string{h.trunk: "trunk\n", h.secret: "secret\n"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "file"), []byte(content), 0o644))
		gittest.InitCommit(t, dir, "initial")
	}
	h.secretHead = strings.TrimSpace(gittest.Run(t, h.secret, "rev-parse", "HEAD"))
	h.mgr = newTestManager(t, tmp)
	h.mount(h.trunk)
	testutil.FailErr(t, "first operation", h.operation(gitexec.AgentEntry(t.Context())))
	h.git = privateGitDirUnder(h.mgr.cfg.BackingDir, h.viewID, ".")
	h.head = h.commit("worker's own", h.run("rev-parse", "HEAD"))
	h.run("update-ref", "HEAD", h.head)
	return h
}

// mount gives the worker a view whose repository lies beside the folder, as a real mount's does.
func (h *hostileRepo) mount(trunk string, authorized ...string) {
	h.t.Helper()
	newMountedViewWithManager(h.t, h.mgr, h.viewID, trunk, authorized...)
	view, err := getManagedView(h.mgr, h.viewID)
	testutil.FailErr(h.t, "find view", err)
	view.kernelMounted = true
}

func (h *hostileRepo) operation(ctx context.Context) error {
	_, finish, _, err := PrepareManagerViewOperation(ctx, h.mgr, h.trunk, "worker-"+h.viewID)
	if err != nil {
		return err
	}
	return finish()
}

func (h *hostileRepo) run(args ...string) string {
	h.t.Helper()
	return strings.TrimSpace(gittest.Run(h.t, h.trunk, append([]string{"--git-dir=" + h.git}, args...)...))
}

func (h *hostileRepo) commit(message string, parents ...string) string {
	h.t.Helper()
	args := []string{"-c", "user.name=w", "-c", "user.email=w@example.com", "commit-tree", "-m", message}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return h.run(append(args, h.run("rev-parse", "HEAD^{tree}"))...)
}

func (h *hostileRepo) write(rel, content string) {
	h.t.Helper()
	path := filepath.Join(h.git, filepath.FromSlash(rel))
	testutil.FailErr(h.t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(h.t, "write "+rel, os.WriteFile(path, []byte(content), 0o755))
}

// link puts a link to target in the place of rel.
func (h *hostileRepo) link(rel, target string) {
	h.t.Helper()
	path := filepath.Join(h.git, filepath.FromSlash(rel))
	testutil.FailErr(h.t, "remove "+rel, os.RemoveAll(path))
	testutil.FailErr(h.t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(h.t, "link "+rel, os.Symlink(target, path))
}

// What a worker writes into its repository never decides what the host's own checks run, and never
// brings an object into the store that only a place outside the repository holds.
func TestAWorkersRepositoryIsOnlyASourceOfObjects(t *testing.T) {
	const refused, kept = true, false
	for _, tc := range []struct {
		name   string
		change func(h *hostileRepo)
		want   bool
	}{
		{"settings that name programs", func(h *hostileRepo) {
			program := "echo x >> " + h.marker
			h.write("config", "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = "+program+"\n\thooksPath = "+h.git+"/planted\n\tsshCommand = "+program+
				"\n\tpager = "+program+"\n\tattributesFile = "+h.git+"/planted/attributes\n[filter \"run\"]\n\tclean = "+program+"\n\tprocess = "+program+"\n\trequired = true\n[include]\n\tpath = "+h.secret+"/.git/config\n")
			h.write("planted/attributes", "* filter=run\n")
			h.write("info/attributes", "* filter=run\n")
			h.write("planted/post-index-change", "#!/bin/sh\n"+program+"\n")
		}, kept},
		{"hooks", func(h *hostileRepo) {
			for _, hook := range []string{"post-index-change", "reference-transaction", "pre-auto-gc"} {
				h.write("hooks/"+hook, "#!/bin/sh\necho x >> "+h.marker+"\n")
			}
		}, kept},
		{"settings naming another repository's work tree and format", func(h *hostileRepo) {
			h.write("config", "[core]\n\trepositoryformatversion = 1\n\tworktree = "+h.secret+"\n[extensions]\n\tpartialClone = origin\n\tworktreeConfig = true\n[remote \"origin\"]\n\turl = "+h.secret+"\n\tpromisor = true\n\tuploadpack = echo x >> "+h.marker+"; git-upload-pack\n")
		}, kept},
		{"a missing object its settings would fetch", func(h *hostileRepo) {
			h.write("config", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tpartialClone = origin\n[remote \"origin\"]\n\turl = "+h.secret+"\n\tpromisor = true\n\tuploadpack = echo x >> "+h.marker+"; git-upload-pack\n")
			h.write("refs/heads/fetched", h.secretHead+"\n")
		}, refused},
		{"alternates naming another repository", func(h *hostileRepo) {
			h.write("objects/info/alternates", h.mgr.store.ObjectsDir()+"\n"+h.secret+"/.git/objects\n")
			h.write("refs/heads/borrowed", h.secretHead+"\n")
		}, refused},
		{"a detached HEAD at a borrowed commit", func(h *hostileRepo) {
			h.write("objects/info/alternates", h.secret+"/.git/objects\n")
			h.write("HEAD", h.secretHead+"\n")
		}, refused},
		{"a replacement that hides history", func(h *hostileRepo) {
			h.write("refs/replace/"+h.head, h.commit("no parent")+"\n")
		}, kept},
		{"HEAD as a link", func(h *hostileRepo) { h.link("HEAD", h.secret+"/.git/HEAD") }, refused},
		{"index as a link", func(h *hostileRepo) { h.link("index", h.secret+"/.git/index") }, refused},
		{"packed refs as a link", func(h *hostileRepo) { h.link("packed-refs", h.secret+"/.git/HEAD") }, refused},
		{"a ref as a link", func(h *hostileRepo) { h.link("refs/heads/linked", h.secret+"/.git/HEAD") }, refused},
		{"refs as a link", func(h *hostileRepo) { h.link("refs", h.secret+"/.git/refs") }, refused},
		{"objects as a link", func(h *hostileRepo) { h.link("objects", h.secret+"/.git/objects") }, refused},
		{"object folders as links", func(h *hostileRepo) {
			h.link("objects/"+h.secretHead[:2], h.secret+"/.git/objects/"+h.secretHead[:2])
		}, refused},
		{"packs as a link", func(h *hostileRepo) { h.link("objects/pack", h.secret+"/.git/objects/pack") }, refused},
		{"the repository as a link", func(h *hostileRepo) {
			testutil.FailErr(h.t, "remove repository", os.RemoveAll(h.git))
			testutil.FailErr(h.t, "link repository", os.Symlink(filepath.Join(h.secret, ".git"), h.git))
		}, refused},
		{"a folder above the repository as a link", func(h *hostileRepo) {
			parent := filepath.Dir(h.git)
			testutil.FailErr(h.t, "remove folder", os.RemoveAll(parent))
			testutil.FailErr(h.t, "link folder", os.Symlink(h.secret, parent))
		}, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostileRepo(t)
			tc.change(h)
			view, err := getManagedView(h.mgr, h.viewID)
			testutil.FailErr(t, "find view", err)
			err = retainNewPrivateObjects(gitexec.AgentEntry(t.Context()), h.mgr, view, ".")
			if refusedNow := err != nil; refusedNow != tc.want {
				t.Fatalf("keeping the worker's objects: %v, want refused %t", err, tc.want)
			}
			if storeHasObjectOnDisk(h.mgr.store, h.secretHead) {
				t.Fatal("the store took an object the worker's repository does not hold")
			}
			if _, err := os.Lstat(h.marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a program the worker named ran: %v", err)
			}
			if !tc.want && !storeHasObjectOnDisk(h.mgr.store, h.head) {
				t.Fatal("the worker's own commit was not kept")
			}
		})
	}
}

// A person's own project may borrow its history from another repository, as a clone made with
// --shared or --reference does. What the person's alternates name is followed.
func TestAWorkerContinuesAPersonsBorrowingClone(t *testing.T) {
	for _, option := range []string{"--shared", "--reference"} {
		t.Run(option, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve", err)
			base, trunk := filepath.Join(tmp, "base"), filepath.Join(tmp, "trunk")
			testutil.FailErr(t, "mkdir", os.MkdirAll(base, 0o755))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(base, "file"), []byte("base\n"), 0o644))
			gittest.InitCommit(t, base, "initial")
			args := []string{"clone", "-q", option, base, trunk}
			if option == "--reference" {
				args = []string{"clone", "-q", option, base, "file://" + base, trunk}
			}
			gittest.Run(t, tmp, args...)
			if _, err := os.Stat(filepath.Join(trunk, ".git", "objects", "info", "alternates")); err != nil {
				t.Fatalf("the clone borrows nothing: %v", err)
			}
			h := &hostileRepo{t: t, mgr: newTestManager(t, tmp), viewID: "view-borrowing", trunk: trunk}
			h.mount(trunk, base)
			testutil.FailErr(t, "first operation", h.operation(gitexec.AgentEntry(t.Context())))
			h.git = privateGitDirUnder(h.mgr.cfg.BackingDir, h.viewID, ".")
			borrowed := h.run("rev-parse", "HEAD")
			h.head = h.commit("worker's own", borrowed)
			h.run("update-ref", "HEAD", h.head)
			testutil.FailErr(t, "next operation", h.operation(gitexec.AgentEntry(t.Context())))
			for _, oid := range []string{borrowed, h.head} {
				if !storeHasObjectOnDisk(h.mgr.store, oid) {
					t.Fatalf("%s was not kept", oid)
				}
			}
		})
	}
}

func TestABorrowingCloneWithoutItsLenderNamesTheMissingFolder(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	base, trunk := filepath.Join(tmp, "base"), filepath.Join(tmp, "trunk")
	testutil.FailErr(t, "mkdir", os.MkdirAll(base, 0o755))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(base, "file"), []byte("base\n"), 0o644))
	gittest.InitCommit(t, base, "initial")
	gittest.Run(t, tmp, "clone", "-q", "--shared", base, trunk)
	h := &hostileRepo{t: t, mgr: newTestManager(t, tmp), viewID: "view-lender", trunk: trunk}
	h.mount(trunk)
	err = h.operation(gitexec.AgentEntry(t.Context()))
	if !errors.Is(err, ErrUnauthorizedGitTarget) || !strings.Contains(err.Error(), filepath.Join(base, ".git", "objects")) {
		t.Fatalf("a lender in no folder of the project: %v", err)
	}
}

func TestARepositorySwappedDuringTheCheckIsRefused(t *testing.T) {
	h := newHostileRepo(t)
	view, err := getManagedView(h.mgr, h.viewID)
	testutil.FailErr(t, "find view", err)
	opened, err := openViewRepo(h.mgr, view, h.git)
	testutil.FailErr(t, "open repository", err)
	defer opened.close()
	tips, _, err := opened.tips(t.Context(), h.mgr.store.ObjectsDir())
	testutil.FailErr(t, "read tips", err)
	testutil.FailErr(t, "move repository away", os.Rename(h.git, h.git+".old"))
	testutil.FailErr(t, "put another in its place", os.CopyFS(h.git, os.DirFS(filepath.Join(h.secret, ".git"))))
	if _, err := opened.retain(t.Context(), h.mgr.store, tips); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("a swapped repository after a command: %v", err)
	}
	_, named, err := opened.checkpointState()
	testutil.FailErr(t, "read the opened repository", err)
	tips, err = named.tips(t.Context(), h.mgr.store.ObjectsDir())
	testutil.FailErr(t, "read its tips", err)
	if _, err := opened.retain(t.Context(), h.mgr.store, tips); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("a swapped repository at a checkpoint: %v", err)
	}
	if storeHasObjectOnDisk(h.mgr.store, h.secretHead) {
		t.Fatal("the store took an object of the repository put in its place")
	}
}

// Writes wait while a checkpoint reads the repositories, so Git lists their staged files only afterwards.
func TestRepositoriesOfAHeldViewAreReadWithoutGit(t *testing.T) {
	h := newHostileRepo(t)
	file := filepath.Join(t.TempDir(), "staged")
	testutil.FailErr(t, "write file", os.WriteFile(file, []byte("staged only\n"), 0o644))
	staged := h.run("hash-object", "-w", file)
	h.run("update-index", "--add", "--cacheinfo", "100644,"+staged+",staged")
	own := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(own, "file"), []byte("own\n"), 0o644))
	gittest.InitCommit(t, own, "own")
	testutil.FailErr(t, "stage file", os.WriteFile(filepath.Join(own, "staged"), []byte("staged only\n"), 0o644))
	gittest.Run(t, own, "add", "staged")
	source := MadeSource{Open: func(entry layeredfs.ChangeEntry) (io.ReadCloser, error) {
		return os.Open(filepath.Join(own, strings.TrimPrefix(entry.Path.Rel, "own/")))
	}}
	testutil.FailErr(t, "list repository", filepath.WalkDir(filepath.Join(own, ".git"), func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(own, name)
		source.Held = append(source.Held, layeredfs.ChangeEntry{
			Kind: layeredfs.EntryRegular, Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "own/" + filepath.ToSlash(rel)},
		})
		return err
	}))

	// Git refuses to start here.
	held := gitexec.WithAgentLaunch(t.Context(), gitexec.AgentLaunch{Plan: exec.HostLaunch("git")})
	project, err := h.mgr.ReadCheckpointGitState(held, h.viewID, ".", "checkpoint")
	testutil.FailErr(t, "read the project's repository", err)
	defer project.Close()
	made, err := h.mgr.MadeRepositories(held, h.viewID, source, false)
	testutil.FailErr(t, "read the worker's repository", err)
	if len(made) != 1 {
		t.Fatalf("found %d repositories of the worker", len(made))
	}
	defer made[0].Close()

	state, err := project.Retain(t.Context())
	testutil.FailErr(t, "keep the project's repository", err)
	kept, err := made[0].Retain(t.Context(), h.mgr, "checkpoint")
	testutil.FailErr(t, "keep the worker's repository", err)
	if !slices.Contains(state.Artifact.ReachableOIDs, staged) || !slices.Contains(kept, staged) {
		t.Fatalf("a staged file is not kept: %v, %v", state.Artifact.ReachableOIDs, kept)
	}
}

// The checks reach places a command must not, so a command's own launch never runs them.
func TestRepositoryChecksRefuseACommandsLaunch(t *testing.T) {
	h := newHostileRepo(t)
	launched := gitexec.WithAgentLaunch(t.Context(), gitexec.AgentLaunch{Plan: exec.HostLaunch("git")})
	if err := h.operation(launched); !errors.Is(err, errCheckUnderAgentLaunch) {
		t.Fatalf("under a command's launch: %v", err)
	}
}

func TestRepositoryChecksReachOnlyTheirOwnFolders(t *testing.T) {
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	t.Setenv("LYCAON_CONFIG_DIR", base)
	everyCommand := filepath.Join(base, "every-command")
	testutil.FailErr(t, "mkdir standing root", os.MkdirAll(everyCommand, 0o755))
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", everyCommand)
	backing := enginepaths.PrivateGitDirUnder(enginepaths.WorkerBranchesRootUnder(base))
	store, err := NewRetainedObjectStore(retainedStoreDir(backing))
	testutil.FailErr(t, "open store", err)
	other := filepath.Join(viewDirUnder(backing, "other"), "repo")
	testutil.FailErr(t, "mkdir other", os.MkdirAll(other, 0o755))
	testutil.FailErr(t, "write other", os.WriteFile(filepath.Join(other, "file"), []byte("x\n"), 0o644))
	gittest.InitCommit(t, other, "initial")
	head := strings.TrimSpace(gittest.Run(t, other, "rev-parse", "HEAD"))
	_, _, err = store.ImportRepositoryObjects(gitexec.AgentEntry(t.Context()), []string{filepath.Join(other, ".git", "objects")}, []string{head})
	testutil.FailErr(t, "import", err)

	check, err := newCheckRepo(store.ObjectsDir())
	testutil.FailErr(t, "open check repository", err)
	defer check.close()
	for _, tc := range []struct {
		name    string
		args    []string
		allowed bool
	}{
		{"read the retained objects", []string{"cat-file", "-e", head}, true},
		{"write its own folder", []string{"update-ref", "refs/heads/x", head}, true},
		{"read another worker's repository", []string{"--git-dir=" + filepath.Join(other, ".git"), "cat-file", "-e", head}, false},
		{"write the retained objects", []string{"init", "-q", "--bare", filepath.Join(store.ObjectsDir(), "new")}, false},
		{"write a folder every command may write", []string{"init", "-q", "--bare", filepath.Join(everyCommand, "new")}, false},
		{"write another worker's folder", []string{"init", "-q", "--bare", filepath.Join(other, "new")}, false},
	} {
		if err := check.run(gitexec.AgentEntry(t.Context()), tc.args, gitexec.Opts{}, io.Discard); (err == nil) != tc.allowed {
			t.Errorf("%s: %v, want allowed %t", tc.name, err, tc.allowed)
		}
	}
}

// Git may record whole folders in the index as trees, which a fresh commit of the worker's is the only
// one to name so far.
func TestAnIndexThatHoldsFoldersIsRead(t *testing.T) {
	h := newHostileRepo(t)
	source := filepath.Join(t.TempDir(), "source")
	for _, dir := range []string{"near", "far"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(source, dir), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(source, dir, "file"), []byte(dir+"\n"), 0o644))
	}
	gittest.InitCommit(t, source, "folders")
	gittest.Run(t, source, "sparse-checkout", "set", "--cone", "--sparse-index", "near")
	far := strings.TrimSpace(gittest.Run(t, source, "rev-parse", "HEAD:far"))
	if staged := gittest.Run(t, source, "ls-files", "--sparse", "--stage"); !strings.Contains(staged, far) {
		t.Fatalf("the index holds no folder: %s", staged)
	}
	testutil.FailErr(t, "copy objects", copyMetadataTree(filepath.Join(source, ".git", "objects"), filepath.Join(h.git, "objects")))
	index, err := os.ReadFile(filepath.Join(source, ".git", "index"))
	testutil.FailErr(t, "read index", err)
	h.write("index", string(index))
	testutil.FailErr(t, "next operation", h.operation(gitexec.AgentEntry(t.Context())))
	if !storeHasObjectOnDisk(h.mgr.store, far) {
		t.Fatal("the staged folder was not kept")
	}
}

func TestOpeningTheStoreRemovesChecksAStopLeftBehind(t *testing.T) {
	dir := t.TempDir()
	store, err := NewRetainedObjectStore(dir)
	testutil.FailErr(t, "open store", err)
	running, err := newCheckRepo(store.ObjectsDir())
	testutil.FailErr(t, "start a check", err)
	defer running.close()
	abandoned := filepath.Join(dir, checkRepoPrefix+"abandoned")
	testutil.FailErr(t, "leave a check behind", os.MkdirAll(filepath.Join(abandoned, "objects"), 0o755))
	_, err = NewRetainedObjectStore(dir)
	testutil.FailErr(t, "open store again", err)
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an abandoned check is still there: %v", err)
	}
	if _, err := os.Stat(running.dir); err != nil {
		t.Fatalf("a running check lost its folder: %v", err)
	}
}
