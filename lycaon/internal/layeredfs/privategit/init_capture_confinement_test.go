package privategit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func seedMinimalGitLayout(t *testing.T, linked bool) sourceRepoLayout {
	t.Helper()
	base := t.TempDir()
	commonDir := filepath.Join(base, "common")
	gitDir := commonDir
	if linked {
		gitDir = filepath.Join(commonDir, "worktrees", "wt1")
	}
	for _, dir := range []string{
		filepath.Join(commonDir, "refs", "heads"),
		filepath.Join(commonDir, "logs", "refs", "heads"),
		filepath.Join(commonDir, "info"),
		filepath.Join(gitDir, "logs"),
	} {
		testutil.FailErr(t, "mkdir git layout", os.MkdirAll(dir, 0o755))
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write config", os.WriteFile(filepath.Join(commonDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644))
	testutil.FailErr(t, "write main ref", os.WriteFile(filepath.Join(commonDir, "refs", "heads", "main"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644))
	testutil.FailErr(t, "write log", os.WriteFile(filepath.Join(commonDir, "logs", "refs", "heads", "main"), []byte("log\n"), 0o644))
	testutil.FailErr(t, "write exclude", os.WriteFile(filepath.Join(commonDir, "info", "exclude"), []byte("*.tmp\n"), 0o644))
	if linked {
		testutil.FailErr(t, "write wt HEAD log", os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), []byte("wtlog\n"), 0o644))
	}
	return sourceRepoLayout{
		worktreeDir:  base,
		gitDir:       gitDir,
		commonDir:    commonDir,
		isLinkedWT:   linked,
		worktreeName: "wt1",
	}
}

func TestCaptureMetadataThroughHeldRootsLinkedWorktree(t *testing.T) {
	layout := seedMinimalGitLayout(t, true)
	stageDir := t.TempDir()

	digests, hasLock, err := copyAndDigestCapturedMetadataToStage(layout, stageDir, MountedWorktree, requireComplete)
	testutil.FailErr(t, "capture linked worktree metadata", err)
	if hasLock {
		t.Fatal("unexpected lock detected")
	}
	if digests["HEAD"] == "" || digests["refs/heads/main"] == "" {
		t.Fatalf("missing digests: %+v", digests)
	}
	gotLog, err := os.ReadFile(filepath.Join(stageDir, "logs", "HEAD"))
	testutil.FailErr(t, "read staged worktree HEAD log", err)
	if string(gotLog) != "wtlog\n" {
		t.Fatalf("staged HEAD log = %q, want %q", string(gotLog), "wtlog\n")
	}
}

func TestCaptureMetadataRejectsSymlinksAndHookRace(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	testutil.FailErr(t, "write outside secret", os.WriteFile(outside, []byte("secret\n"), 0o600))

	t.Run("symlink in refs", func(t *testing.T) {
		layout := seedMinimalGitLayout(t, false)
		testutil.FailErr(t, "symlink ref", os.Symlink(outside, filepath.Join(layout.commonDir, "refs", "heads", "evil")))
		if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir(), MountedWorktree, requireComplete); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlink in logs", func(t *testing.T) {
		layout := seedMinimalGitLayout(t, false)
		testutil.FailErr(t, "symlink log", os.Symlink(outside, filepath.Join(layout.commonDir, "logs", "evil")))
		if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir(), MountedWorktree, requireComplete); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlink race during capture verification hook", func(t *testing.T) {
		layout := seedMinimalGitLayout(t, false)
		stageDir := filepath.Join(t.TempDir(), "stage")
		testutil.FailErr(t, "mkdir stage", os.MkdirAll(stageDir, 0o755))

		ok, err := tryCaptureSourceMetadataOnce(layout, stageDir, MountedWorktree, requireComplete, 1, func(string, int) {
			headPath := filepath.Join(layout.gitDir, "HEAD")
			_ = os.Remove(headPath)
			_ = os.Symlink(outside, headPath)
		})
		if ok || !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("tryCaptureSourceMetadataOnce = (%v, %v), want (false, ErrUnauthorizedGitTarget)", ok, err)
		}
		if _, statErr := os.Stat(stageDir); !os.IsNotExist(statErr) {
			t.Fatalf("stage dir not cleaned up after race: %v", statErr)
		}
	})

	t.Run("walkRootTree and readRegularFromRoot error branches", func(t *testing.T) {
		base := t.TempDir()
		testutil.FailErr(t, "write regular", os.WriteFile(filepath.Join(base, "file.txt"), []byte("ok"), 0o644))
		testutil.FailErr(t, "symlink dir", os.Symlink(t.TempDir(), filepath.Join(base, "linkdir")))

		root, err := os.OpenRoot(base)
		testutil.FailErr(t, "open root", err)
		defer func() { _ = root.Close() }()

		noop := func(string, fs.DirEntry) error { return nil }
		if err := walkRootTree(root, "missing", noop); !os.IsNotExist(err) {
			t.Fatalf("walkRootTree(missing) = %v, want IsNotExist", err)
		}
		if err := walkRootTree(root, "linkdir", noop); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("walkRootTree(linkdir) = %v, want ErrUnauthorizedGitTarget", err)
		}
		if err := walkRootTree(root, "file.txt", noop); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("walkRootTree(file.txt) = %v, want ErrUnauthorizedGitTarget", err)
		}

		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			unreadable := filepath.Join(base, "unreadable.txt")
			testutil.FailErr(t, "write unreadable", os.WriteFile(unreadable, []byte("x"), 0o000))
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
			if _, _, err := readBoundedRegularFromRoot(root, "unreadable.txt", maxGitMetadataBytes); err == nil {
				t.Fatal("readBoundedRegularFromRoot succeeded on 0000 file")
			}

			lockedDir := filepath.Join(base, "lockeddir")
			testutil.FailErr(t, "mkdir locked", os.Mkdir(lockedDir, 0o000))
			t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })
			if err := walkRootTree(root, "lockeddir", noop); err == nil {
				t.Fatal("walkRootTree succeeded on 0000 dir")
			}
		}
	})
}

func TestResolvedRepositoryRefusesAReplacedAncestor(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	folder := filepath.Join(parent, ".git")
	testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o700))
	name, err := ResolveProjectPath(folder)
	testutil.FailErr(t, "resolve repository", err)
	held, err := openResolvedFolder(name)
	testutil.FailErr(t, "open resolved repository", err)
	defer func() { _ = held.Close() }()

	// Replace only the spelling of a parent, keeping even the final directory
	// identity unchanged. A second lookup by absolute name would still agree.
	moved := filepath.Join(base, "moved")
	testutil.FailErr(t, "move parent", os.Rename(parent, moved))
	testutil.FailErr(t, "alias moved parent", os.Symlink(moved, parent))
	current, err := os.Lstat(name)
	testutil.FailErr(t, "find same folder", err)
	original, err := held.Stat(".")
	testutil.FailErr(t, "inspect held folder", err)
	if !os.SameFile(original, current) {
		t.Fatal("the link must still point to the original folder")
	}
	reopened, err := openResolvedFolder(name)
	if err == nil {
		_ = reopened.Close()
	}
	if !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("open through a replaced parent returned %v", err)
	}
}

func TestProjectGitFolderRejectsLinksAtTheLastComponent(t *testing.T) {
	parent := t.TempDir()
	folder := filepath.Join(parent, "real")
	testutil.FailErr(t, "create repository", os.Mkdir(folder, 0o700))
	link := filepath.Join(parent, "alias")
	testutil.FailErr(t, "link repository", os.Symlink(folder, link))
	for _, suffix := range []string{"", "/", "/."} {
		root, err := OpenProjectGitFolder(link + suffix)
		if err == nil {
			_ = root.Close()
		}
		if !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Errorf("link with suffix %q returned %v", suffix, err)
		}
	}
}

func TestWalkUserRepoTreePropagatesCallbackNotExist(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(dir, "sub"), 0o700))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("x"), 0o600))
	root, err := os.OpenRoot(dir)
	testutil.FailErr(t, "open root", err)
	defer func() { _ = root.Close() }()

	err = walkUserRepoTree(root, ".", func(rel string, d fs.DirEntry) error {
		if !d.IsDir() && filepath.ToSlash(rel) == "sub/file" {
			return fs.ErrNotExist
		}
		return nil
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("walkUserRepoTree callback ErrNotExist = %v, want fs.ErrNotExist", err)
	}
}

func TestStrictWalkRootTreeRefusesDisappearedSubfolder(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "aaa")
	testutil.FailErr(t, "mkdir aaa", os.MkdirAll(sub, 0o700))
	testutil.FailErr(t, "write zzz", os.WriteFile(filepath.Join(dir, "zzz"), []byte("ok"), 0o600))
	root, err := os.OpenRoot(dir)
	testutil.FailErr(t, "open root", err)
	defer func() { _ = root.Close() }()

	err = walkRootTree(root, ".", func(rel string, d fs.DirEntry) error {
		if d.IsDir() && rel == "aaa" {
			return os.RemoveAll(sub)
		}
		return nil
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("strict walkRootTree on disappeared subfolder = %v, want fs.ErrNotExist", err)
	}
}
