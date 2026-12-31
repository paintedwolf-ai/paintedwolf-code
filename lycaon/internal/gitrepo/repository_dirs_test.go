package gitrepo

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func mkdirs(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		testutil.FailErr(t, "mkdir "+path, os.MkdirAll(path, 0o755))
	}
}

func writeText(t *testing.T, path, text string) {
	t.Helper()
	testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o644))
}

func bare(t *testing.T, dir string) {
	t.Helper()
	mkdirs(t, filepath.Join(dir, "objects", "info"), filepath.Join(dir, "refs"))
	writeText(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
}

// A linked worktree opens its own git directory and the main repository's.
func TestRepositoryDirsFollowALinkedWorktree(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	main := filepath.Join(root, "main", ".git")
	linked := filepath.Join(main, "worktrees", "feature")
	mkdirs(t, filepath.Join(main, "objects"), linked, filepath.Join(root, "feature"))
	writeText(t, filepath.Join(linked, "commondir"), "../..\n")
	writeText(t, filepath.Join(root, "feature", ".git"), "gitdir: "+linked+"\n")

	own, shared, err := RepositoryDirs(filepath.Join(root, "feature"))
	if err != nil || len(shared) != 0 {
		t.Fatalf("err %v, shared %v", err, shared)
	}
	if want := []string{linked, main, filepath.Join(main, "objects")}; !slices.Equal(own, want) {
		t.Fatalf("own %v, want %v", own, want)
	}
}

// A .git symlink to a gitfile opens what the gitfile names, as Git follows it.
func TestRepositoryDirsFollowASymlinkedGitfile(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	main := filepath.Join(root, "main", ".git")
	linked := filepath.Join(main, "worktrees", "feature")
	mkdirs(t, filepath.Join(main, "objects"), linked, filepath.Join(root, "feature"), filepath.Join(root, "pointers"))
	writeText(t, filepath.Join(linked, "commondir"), "../..\n")
	writeText(t, filepath.Join(root, "pointers", "feature.gitfile"), "gitdir: "+linked+"\n")
	testutil.FailErr(t, "link .git", os.Symlink(filepath.Join(root, "pointers", "feature.gitfile"), filepath.Join(root, "feature", ".git")))

	own, _, err := RepositoryDirs(filepath.Join(root, "feature"))
	if want := []string{linked, main, filepath.Join(main, "objects")}; err != nil || !slices.Equal(own, want) {
		t.Fatalf("own %v (err %v), want %v", own, err, want)
	}
}

// A bare repository's alternates, relative, quoted and chained, are the
// object stores it reads; a symlinked store resolves to its target.
func TestRepositoryDirsFollowAlternatesAndSymlinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	repo, first, second := filepath.Join(root, "repo.git"), filepath.Join(root, "first"), filepath.Join(root, "with space")
	bare(t, repo)
	mkdirs(t, filepath.Join(first, "objects", "info"), filepath.Join(second, "objects"), filepath.Join(root, "real-objects", "info"))
	writeText(t, filepath.Join(repo, "objects", "info", "alternates"), "# shared\n../../first/objects\n")
	writeText(t, filepath.Join(first, "objects", "info", "alternates"), `"`+filepath.Join(second, "objects")+`"`+"\n")

	own, shared, err := RepositoryDirs(repo)
	if err != nil || !slices.Equal(own, []string{repo, filepath.Join(repo, "objects")}) {
		t.Fatalf("err %v, own %v", err, own)
	}
	if want := []string{filepath.Join(first, "objects"), filepath.Join(second, "objects")}; !slices.Equal(shared, want) {
		t.Fatalf("shared %v, want %v", shared, want)
	}

	linked := filepath.Join(root, "linked.git")
	mkdirs(t, filepath.Join(linked, "refs"))
	writeText(t, filepath.Join(linked, "HEAD"), "ref: refs/heads/main\n")
	testutil.FailErr(t, "symlink objects", os.Symlink(filepath.Join(root, "real-objects"), filepath.Join(linked, "objects")))
	own, _, err = RepositoryDirs(linked)
	if err != nil || !slices.Contains(own, filepath.Join(root, "real-objects")) {
		t.Fatalf("err %v, own %v; want the symlink target", err, own)
	}

	if _, _, err := RepositoryDirs(filepath.Join(root, "first")); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("a directory that is not a repository: %v", err)
	}
}

// A worktree made from a checkout with linked storage opens its own git directory,
// the linked checkout's registry directory named by commondir, and the shared storage.
func TestRepositoryDirsFollowAWorktreeOfLinkedStorage(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	source := filepath.Join(root, "source", ".git")
	bare(t, source)
	mkdirs(t, filepath.Join(source, "info"))
	writeText(t, filepath.Join(source, "config"), "[core]\n")
	writeText(t, filepath.Join(source, "packed-refs"), "")

	workdir := filepath.Join(root, "workdir", ".git")
	linked := filepath.Join(workdir, "worktrees", "topic")
	mkdirs(t, workdir, linked, filepath.Join(root, "topic"))
	for _, name := range storageParts {
		testutil.FailErr(t, "link "+name, os.Symlink(filepath.Join(source, name), filepath.Join(workdir, name)))
	}
	writeText(t, filepath.Join(workdir, "HEAD"), "ref: refs/heads/main\n")
	writeText(t, filepath.Join(linked, "commondir"), "../..\n")
	writeText(t, filepath.Join(root, "topic", ".git"), "gitdir: "+linked+"\n")

	own, shared, err := RepositoryDirs(filepath.Join(root, "topic"))
	if err != nil || len(shared) != 0 {
		t.Fatalf("err %v, shared %v", err, shared)
	}
	want := []string{linked, workdir, source, filepath.Join(source, "objects")}
	if !slices.Equal(own, want) {
		t.Fatalf("own %v, want %v", own, want)
	}

	// Unreadable linked storage is unknown (not ErrNotRepository).
	if os.Geteuid() != 0 {
		testutil.FailErr(t, "unreadable source", os.Chmod(source, 0o000))
		t.Cleanup(func() { _ = os.Chmod(source, 0o700) })
		if _, err := Discover(filepath.Join(root, "topic")); err == nil || errors.Is(err, ErrNotRepository) {
			t.Fatalf("Discover with unreadable linked storage = %v, want non-ErrNotRepository error", err)
		}
		if _, _, err := RepositoryDirs(filepath.Join(root, "topic")); err == nil || errors.Is(err, ErrNotRepository) {
			t.Fatalf("RepositoryDirs with unreadable linked storage = %v, want non-ErrNotRepository error", err)
		}
		testutil.FailErr(t, "restore source mode", os.Chmod(source, 0o700))
	}
}

// LinkedStorageMissing distinguishes a moved-away source from a partial or deep link,
// and PartsNotLinkedWith only lists parts when the link itself has a matching storage name.
func TestLinkedStorageMissingAndPartsNotLinkedWith(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	source := filepath.Join(root, "source", ".git")
	bare(t, source)
	mkdirs(t, filepath.Join(source, "info"))
	writeText(t, filepath.Join(source, "config"), "[core]\n")
	writeText(t, filepath.Join(source, "packed-refs"), "")

	workdir := filepath.Join(root, "workdir", ".git")
	mkdirs(t, workdir)
	for _, name := range storageParts {
		testutil.FailErr(t, "link "+name, os.Symlink(filepath.Join(source, name), filepath.Join(workdir, name)))
	}
	if LinkedStorageMissing(workdir, "refs") {
		t.Fatal("present source reported missing")
	}
	if LinkedStorageMissing(workdir, "HEAD") {
		t.Fatal("non-storage part reported missing")
	}

	moved := filepath.Join(root, "moved-source")
	testutil.FailErr(t, "move source", os.Rename(filepath.Join(root, "source"), moved))
	if !LinkedStorageMissing(workdir, "refs") {
		t.Fatal("moved-away source not reported missing")
	}

	partial := filepath.Join(root, "partial", ".git")
	mkdirs(t, partial)
	testutil.FailErr(t, "link mismatched name", os.Symlink(filepath.Join(root, "outside"), filepath.Join(partial, "refs")))
	if got := PartsNotLinkedWith(partial, "refs"); len(got) != 0 {
		t.Fatalf("mismatched base name PartsNotLinkedWith = %v, want empty", got)
	}
	if got := PartsNotLinkedWith(partial, "refs/heads/x"); len(got) != 0 {
		t.Fatalf("deep link PartsNotLinkedWith = %v, want empty", got)
	}
}

func TestRepositoryDirsRejectsAPartialStoreList(t *testing.T) {
	for _, name := range []string{"objects", "objects/info/alternates"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			broken := filepath.Join(root, ".git", name)
			mkdirs(t, filepath.Dir(broken))
			testutil.FailErr(t, "link store", os.Symlink(broken, broken))
			own, shared, err := RepositoryDirs(root)
			if err == nil || errors.Is(err, ErrNotRepository) || len(own)+len(shared) != 0 {
				t.Fatalf("incomplete layout returned %v, %v, %v", own, shared, err)
			}
		})
	}
}
