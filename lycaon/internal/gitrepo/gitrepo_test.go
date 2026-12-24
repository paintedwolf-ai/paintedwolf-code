package gitrepo_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
)

// plainRepo writes the .git directory layout an ordinary clone has, without running git.
func plainRepo(t *testing.T) string {
	t.Helper()
	root := canonicalTempDir(t)
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	testutil.FailErr(t, "write config", os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n\tbare = false\n"), 0o644))
	return root
}

// canonicalTempDir returns a temp dir already in the spelling Discover reports, so a
// comparison is about discovery rather than about /var vs /private/var on darwin.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := gitrepo.CanonicalDir(t.TempDir())
	if dir == "" {
		t.Fatal("temp dir did not canonicalize")
	}
	return dir
}

func TestDiscoverFindsRootFromSubdirectory(t *testing.T) {
	root := plainRepo(t)
	sub := filepath.Join(root, "packages", "web", "src")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))

	repo, err := gitrepo.Discover(sub)
	testutil.FailErr(t, "discover", err)
	if repo.Root != root {
		t.Fatalf("Root = %q, want %q", repo.Root, root)
	}
	if want := filepath.Join(root, ".git"); repo.GitDir != want {
		t.Fatalf("GitDir = %q, want %q", repo.GitDir, want)
	}
	if repo.CommonDir != repo.GitDir {
		t.Fatalf("CommonDir = %q, want it to equal GitDir %q", repo.CommonDir, repo.GitDir)
	}
}

func TestDiscoverReportsOneIdentityForEveryDirectoryInTheRepo(t *testing.T) {
	root := plainRepo(t)
	web := filepath.Join(root, "packages", "web")
	testutil.FailErr(t, "mkdir web", os.MkdirAll(web, 0o755))

	top, err := gitrepo.Discover(root)
	testutil.FailErr(t, "discover", err)
	sub, err := gitrepo.Discover(web)
	testutil.FailErr(t, "discover", err)
	if top != sub {
		t.Fatalf("two roots in one checkout disagreed: %+v vs %+v", top, sub)
	}
}

func TestDiscoverOutsideAnyRepository(t *testing.T) {
	for _, dir := range []string{canonicalTempDir(t), filepath.Join(canonicalTempDir(t), "absent", "folder"), ""} {
		if repo, err := gitrepo.Discover(dir); !errors.Is(err, gitrepo.ErrNotRepository) {
			t.Fatalf("Discover(%q) returned %+v, %v", dir, repo, err)
		}
	}
}

// Each path that is read to find a repository may be missing, unreadable or
// something else. "No repository" is the answer only when no .git entry exists;
// whatever leaves the layout open is neither that nor a layout.
func TestOnlyAMissingEntryMeansNoRepository(t *testing.T) {
	const none, open, known = "no repository", "not known", "known"
	loop := func(path string) error { return os.Symlink(path, path) }
	states := map[string]func(path string) error{
		"missing":       func(string) error { return nil },
		"unreadable":    loop,
		"dangling link": func(path string) error { return os.Symlink(path+"-gone", path) },
		"empty file":    func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"empty folder":  func(path string) error { return os.Mkdir(path, 0o755) },
	}
	// An empty folder is a layout of its own, and so is one without commondir.
	want := map[string]map[string]string{
		"entry":     {"missing": none, "empty folder": known},
		"folder":    {"empty folder": known},
		"commondir": {"missing": known, "dangling link": known},
	}
	for part, answers := range want {
		for state, put := range states {
			t.Run(part+" "+state, func(t *testing.T) {
				gitDir := filepath.Join(plainRepo(t), ".git", "worktrees", "side")
				testutil.FailErr(t, "make checkout folder", os.MkdirAll(gitDir, 0o755))
				testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600))
				checkout := canonicalTempDir(t)
				testutil.FailErr(t, "write .git", os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
				path := map[string]string{
					"entry": filepath.Join(checkout, ".git"), "folder": gitDir, "commondir": filepath.Join(gitDir, "commondir"),
				}[part]
				testutil.FailErr(t, "remove "+part, os.RemoveAll(path))
				testutil.FailErr(t, "put "+state, put(path))

				answer := func(err error) string {
					switch {
					case err == nil:
						return known
					case errors.Is(err, gitrepo.ErrNotRepository):
						return none
					}
					return open
				}
				expected := answers[state]
				if expected == "" {
					expected = open
				}
				repo, err := gitrepo.Discover(filepath.Join(checkout, "folder"))
				if got := answer(err); got != expected {
					t.Errorf("Discover answers %q with %v, want %q", got, err, expected)
				}
				if (repo.Root == checkout) != (expected != none) || (repo.GitDir != "" && repo.CommonDir != "") != (expected == known) {
					t.Errorf("Discover returned %+v for %q", repo, expected)
				}
				if gitrepo.MayHold(checkout) != (expected != none) {
					t.Errorf("MayHold is %t for %q", gitrepo.MayHold(checkout), expected)
				}
				if _, _, err := gitrepo.RepositoryDirs(checkout); part != "entry" && answer(err) != expected {
					t.Errorf("RepositoryDirs answers %q with %v, want %q", answer(err), err, expected)
				}
			})
		}
	}
}

func TestDiscoverLinkedWorktreeResolvesGitDirAndCommonDir(t *testing.T) {
	main := plainRepo(t)
	commonDir := filepath.Join(main, ".git")
	gitDir := filepath.Join(commonDir, "worktrees", "feature")
	testutil.FailErr(t, "mkdir worktree gitdir", os.MkdirAll(gitDir, 0o755))
	// Relative, the way git writes it.
	testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644))

	worktree := canonicalTempDir(t)
	testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644))

	repo, err := gitrepo.Discover(worktree)
	testutil.FailErr(t, "discover", err)
	if repo.Root != worktree {
		t.Fatalf("Root = %q, want %q", repo.Root, worktree)
	}
	if repo.GitDir != gitDir {
		t.Fatalf("GitDir = %q, want %q", repo.GitDir, gitDir)
	}
	if repo.CommonDir != commonDir {
		t.Fatalf("CommonDir = %q, want %q", repo.CommonDir, commonDir)
	}
}

func TestDiscoverSubmoduleGitDirIsItsOwnCommonDir(t *testing.T) {
	super := plainRepo(t)
	gitDir := filepath.Join(super, ".git", "modules", "vendor")
	testutil.FailErr(t, "mkdir module gitdir", os.MkdirAll(gitDir, 0o755))

	sub := filepath.Join(super, "vendor")
	testutil.FailErr(t, "mkdir submodule", os.MkdirAll(sub, 0o755))
	// Relative to the work tree holding the pointer, the way git writes it.
	testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../.git/modules/vendor\n"), 0o644))

	repo, err := gitrepo.Discover(sub)
	testutil.FailErr(t, "discover", err)
	if repo.Root != sub {
		t.Fatalf("Root = %q, want the submodule work tree %q", repo.Root, sub)
	}
	if repo.GitDir != gitDir {
		t.Fatalf("GitDir = %q, want %q", repo.GitDir, gitDir)
	}
	if repo.CommonDir != gitDir {
		t.Fatalf("CommonDir = %q, want it to equal GitDir %q", repo.CommonDir, gitDir)
	}
}

func TestLocalConfigFilesCoverCommonAndWorktreeConfig(t *testing.T) {
	root := plainRepo(t)
	repo, err := gitrepo.Discover(root)
	testutil.FailErr(t, "discover", err)
	got := repo.LocalConfigFiles()
	want := []string{
		filepath.Join(root, ".git", "config"),
		filepath.Join(root, ".git", "config.worktree"),
	}
	if len(got) != len(want) {
		t.Fatalf("LocalConfigFiles = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("LocalConfigFiles = %v, want %v", got, want)
		}
	}
}

// An unresolved layout provides no configuration cache inputs.
func TestLocalConfigFilesEmptyWhenLayoutUnresolved(t *testing.T) {
	root := canonicalTempDir(t)
	testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(root, ".git"), []byte("not a gitdir pointer\n"), 0o644))

	repo, err := gitrepo.Discover(root)
	if err == nil || errors.Is(err, gitrepo.ErrNotRepository) {
		t.Fatalf("an unparsable .git pointer is still a repository boundary: %v", err)
	}
	if repo.Root != root {
		t.Fatalf("Root = %q, want %q", repo.Root, root)
	}
	if repo.GitDir != "" || repo.CommonDir != "" {
		t.Fatalf("unresolved layout reported GitDir=%q CommonDir=%q", repo.GitDir, repo.CommonDir)
	}
	if files := repo.LocalConfigFiles(); files != nil {
		t.Fatalf("LocalConfigFiles = %v, want nil", files)
	}
}

func TestIsRootStopsAtTheNameNotTheTarget(t *testing.T) {
	dir := canonicalTempDir(t)
	if gitrepo.IsRoot(dir) {
		t.Fatal("a plain directory is not a repository root")
	}
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	if !gitrepo.IsRoot(dir) {
		t.Fatal("a .git directory marks a repository root")
	}

	linked := canonicalTempDir(t)
	testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: /nowhere\n"), 0o644))
	if !gitrepo.IsRoot(linked) {
		t.Fatal("a .git pointer file marks a repository root")
	}

	dangling := canonicalTempDir(t)
	testutil.FailErr(t, "symlink .git", os.Symlink(filepath.Join(dangling, "missing"), filepath.Join(dangling, ".git")))
	if !gitrepo.IsRoot(dangling) {
		t.Fatal("a dangling .git symlink is still a boundary somebody created")
	}
}

func TestCanonicalDirResolvesSymlinksAndKeepsAbsentPaths(t *testing.T) {
	real := canonicalTempDir(t)
	link := filepath.Join(canonicalTempDir(t), "link")
	testutil.FailErr(t, "symlink", os.Symlink(real, link))
	if got := gitrepo.CanonicalDir(link); got != real {
		t.Fatalf("CanonicalDir(link) = %q, want %q", got, real)
	}

	absent := filepath.Join(real, "not", "created", "yet")
	if got := gitrepo.CanonicalDir(absent); got != absent {
		t.Fatalf("CanonicalDir(absent) = %q, want %q", got, absent)
	}
	if got := gitrepo.CanonicalDir("   "); got != "" {
		t.Fatalf("CanonicalDir(blank) = %q, want \"\"", got)
	}
}

func TestIsGitlinkFileReadsFirstLineOnly(t *testing.T) {
	dir := canonicalTempDir(t)
	gitlink := filepath.Join(dir, ".git")
	testutil.FailErr(t, "write gitlink", os.WriteFile(gitlink, []byte("gitdir: /real/worktree\nsecond line\n"), 0o644))
	if !gitrepo.IsGitlinkFile(gitlink) {
		t.Fatal("IsGitlinkFile rejected valid gitdir pointer")
	}

	// Only the first line counts; a later gitdir: line must not match.
	secondLine := filepath.Join(canonicalTempDir(t), ".git")
	testutil.FailErr(t, "write second-line gitdir", os.WriteFile(secondLine, []byte("not a pointer\ngitdir: /real/worktree\n"), 0o644))
	if gitrepo.IsGitlinkFile(secondLine) {
		t.Fatal("IsGitlinkFile matched gitdir: on second line")
	}

	nonGitName := filepath.Join(dir, "other")
	testutil.FailErr(t, "write other", os.WriteFile(nonGitName, []byte("gitdir: /real/worktree\n"), 0o644))
	if gitrepo.IsGitlinkFile(nonGitName) {
		t.Fatal("IsGitlinkFile matched file not named .git")
	}

	plain := plainRepo(t)
	if gitrepo.IsGitlinkFile(filepath.Join(plain, ".git")) {
		t.Fatal("IsGitlinkFile matched .git directory")
	}
}

func TestScopeIncludesLinkedCheckout(t *testing.T) {
	root := canonicalTempDir(t)
	wt := filepath.Join(root, "worktrees", "feature")
	sub := filepath.Join(root, "vendor", "sub")
	plain := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir wt", os.MkdirAll(filepath.Join(wt, "cmd"), 0o755))
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o755))
	testutil.FailErr(t, "write wt .git", os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /tmp/main/.git/worktrees/feature\n"), 0o644))
	testutil.FailErr(t, "write sub .git", os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../../.git/modules/vendor/sub\n"), 0o644))
	testutil.FailErr(t, "write plain file", os.WriteFile(filepath.Join(plain, "a.go"), []byte("package pkg\n"), 0o644))

	for _, scope := range []struct {
		path string
		want bool
	}{
		{"worktrees/feature/cmd/main.go", true},
		{"worktrees/feature/**", true},
		{"vendor/sub/**", true},
		{"pkg/a.go", false},
		{"pkg/*", false},
		{"../outside/**", false},
	} {
		for _, path := range []string{scope.path, filepath.Join(root, scope.path)} {
			if got := gitrepo.ScopeIncludesLinkedCheckout(root, []string{path}); got != scope.want {
				t.Errorf("scope %q: linked=%t, want %t", path, got, scope.want)
			}
		}
	}

	if !gitrepo.ScopeIncludesLinkedCheckout(root, []string{"worktrees/feature/cmd/main.go"}) {
		t.Fatal("expected write scope inside linked worktree to report true")
	}
	if !gitrepo.ScopeIncludesLinkedCheckout(root, []string{"vendor/sub/**"}) {
		t.Fatal("expected write scope inside submodule to report true")
	}
	if !gitrepo.ScopeIncludesLinkedCheckout(root, []string{"."}) {
		t.Fatal("expected root scope containing linked worktree to report true")
	}
	if !gitrepo.ScopeIncludesLinkedCheckout(wt, []string{"cmd/main.go"}) {
		t.Fatal("expected projectDir at linked worktree root to report true")
	}
	if gitrepo.ScopeIncludesLinkedCheckout(root, []string{"pkg/a.go"}) {
		t.Fatal("expected sibling path outside linked checkouts to report false")
	}
	if gitrepo.ScopeIncludesLinkedCheckout(plainRepo(t), []string{"."}) {
		t.Fatal("expected ordinary .git directory repo to report false")
	}
}
