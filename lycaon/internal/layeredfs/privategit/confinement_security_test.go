package privategit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLowerProviderConfinesSymlinksAndTraversal(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside secret", os.WriteFile(outsideFile, []byte("top-secret\n"), 0o600))

	trunkDir := t.TempDir()
	testutil.FailErr(t, "write normal file", os.WriteFile(filepath.Join(trunkDir, "hello.txt"), []byte("hello\n"), 0o644))
	testutil.FailErr(t, "symlink leaf", os.Symlink(outsideFile, filepath.Join(trunkDir, "leaf-link")))
	testutil.FailErr(t, "symlink dir", os.Symlink(outsideDir, filepath.Join(trunkDir, "dir-link")))

	p := &gitAwareLowerProvider{trunkDir: trunkDir}

	f, entry, err := p.OpenRead("hello.txt")
	testutil.FailErr(t, "open normal file", err)
	raw, err := io.ReadAll(f)
	_ = f.Close()
	testutil.FailErr(t, "read normal file", err)
	if string(raw) != "hello\n" || entry.Kind != layeredfs.EntryRegular {
		t.Fatalf("unexpected normal read: content=%q kind=%v", string(raw), entry.Kind)
	}

	if _, _, err := p.OpenRead("leaf-link"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("OpenRead leaf symlink err = %v, want ErrSymlinkEscape", err)
	}
	if _, _, err := p.OpenRead("dir-link/secret.txt"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("OpenRead ancestor symlink err = %v, want ErrSymlinkEscape", err)
	}
	if _, _, err := p.OpenRead("../outside"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("OpenRead parent traversal err = %v, want ErrSymlinkEscape", err)
	}
	if _, err := p.ReadDir("dir-link"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("ReadDir symlink dir err = %v, want ErrSymlinkEscape", err)
	}
	if _, err := p.Lstat("dir-link/secret.txt"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("Lstat ancestor symlink err = %v, want ErrSymlinkEscape", err)
	}
	if _, err := p.Readlink("dir-link/secret.txt"); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
		t.Fatalf("Readlink ancestor symlink err = %v, want ErrSymlinkEscape", err)
	}

	linkEntry, err := p.Lstat("leaf-link")
	testutil.FailErr(t, "lstat leaf symlink", err)
	if linkEntry.Kind != layeredfs.EntrySymlink || linkEntry.LinkTarget != outsideFile {
		t.Fatalf("lstat leaf symlink = %+v, want symlink to %s", linkEntry, outsideFile)
	}
	gotTarget, err := p.Readlink("leaf-link")
	testutil.FailErr(t, "readlink leaf symlink", err)
	if gotTarget != outsideFile {
		t.Fatalf("readlink = %q, want %q", gotTarget, outsideFile)
	}
}

func TestResolveSourceRepoLayoutLinkedWorktreeAndNegativeConfinement(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret\n"), 0o600))

	t.Run("valid linked worktree resolves cleanly", func(t *testing.T) {
		base := t.TempDir()
		mainGit := filepath.Join(base, "main", ".git")
		wtGit := filepath.Join(mainGit, "worktrees", "wt1")
		wtDir := filepath.Join(base, "wt1")
		for _, dir := range []string{
			filepath.Join(mainGit, "objects"),
			filepath.Join(wtGit, "objects"),
			wtDir,
		} {
			testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
		}
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(mainGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		testutil.FailErr(t, "write config", os.WriteFile(filepath.Join(mainGit, "config"), []byte("[core]\n"), 0o644))
		testutil.FailErr(t, "write .git pointer", os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644))
		testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644))
		testutil.FailErr(t, "write gitdir back-pointer", os.WriteFile(filepath.Join(wtGit, "gitdir"), []byte(filepath.Join(wtDir, ".git")+"\n"), 0o644))

		layout, err := resolveSourceRepoLayout(wtDir, ".", nil, nil)
		testutil.FailErr(t, "resolve linked worktree layout", err)
		if !layout.isLinkedWT || layout.worktreeName != "wt1" {
			t.Fatalf("unexpected linked layout: %+v", layout)
		}
		if layout.commonDir != canonicalCleanPath(mainGit) || layout.gitDir != canonicalCleanPath(wtGit) {
			t.Fatalf("unexpected dirs: common=%q git=%q", layout.commonDir, layout.gitDir)
		}
		if len(layout.objectDirs) != 2 {
			t.Fatalf("objectDirs = %v, want 2 dirs", layout.objectDirs)
		}
	})

	t.Run("oversized .git pointer rejected", func(t *testing.T) {
		wtDir := t.TempDir()
		big := append([]byte("gitdir: "), bytes.Repeat([]byte("a"), int(maxGitPointerBytes)+16)...)
		testutil.FailErr(t, "write oversized .git", os.WriteFile(filepath.Join(wtDir, ".git"), big, 0o644))
		if _, err := resolveSourceRepoLayout(wtDir, ".", nil, nil); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlinked commondir and gitdir rejected", func(t *testing.T) {
		gitDir := t.TempDir()
		testutil.FailErr(t, "symlink commondir", os.Symlink(outside, filepath.Join(gitDir, "commondir")))
		if _, _, err := resolveCommonDirFile(gitDir); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("resolveCommonDirFile symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
		testutil.FailErr(t, "symlink gitdir", os.Symlink(outside, filepath.Join(gitDir, "gitdir")))
		if _, err := readRegularGitFile(filepath.Join(gitDir, "gitdir")); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("readRegularGitFile symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlinked objects and alternates rejected", func(t *testing.T) {
		outsideObj := t.TempDir()
		commonDir := t.TempDir()
		testutil.FailErr(t, "symlink objects", os.Symlink(outsideObj, filepath.Join(commonDir, "objects")))
		if _, err := collectAuthorizedObjectDirs(commonDir, commonDir, []string{commonDir}, nil); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("symlinked objects err = %v, want ErrUnauthorizedGitTarget", err)
		}

		commonDir2 := t.TempDir()
		testutil.FailErr(t, "mkdir objects/info", os.MkdirAll(filepath.Join(commonDir2, "objects", "info"), 0o755))
		testutil.FailErr(t, "symlink alternates", os.Symlink(outside, filepath.Join(commonDir2, "objects", "info", "alternates")))
		if _, err := collectAuthorizedObjectDirs(commonDir2, commonDir2, []string{commonDir2}, nil); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("symlinked alternates err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlinked .gitmodules ignored", func(t *testing.T) {
		wtDir := t.TempDir()
		outsideModules := filepath.Join(t.TempDir(), "modules")
		testutil.FailErr(t, "write outside modules", os.WriteFile(outsideModules, []byte("[submodule \"a\"]\n\tpath = sub/a\n"), 0o600))
		testutil.FailErr(t, "symlink .gitmodules", os.Symlink(outsideModules, filepath.Join(wtDir, ".gitmodules")))
		if got := parseSubmodulePaths(filepath.Join(wtDir, ".gitmodules")); len(got) != 0 {
			t.Fatalf("parseSubmodulePaths followed symlink: %v", got)
		}
	})
}

func TestResolveHeadStateAndRefsConfinement(t *testing.T) {
	outsideDir := t.TempDir()
	oid := "0123456789abcdef0123456789abcdef01234567"
	outsideRef := filepath.Join(outsideDir, "escaped-ref")
	testutil.FailErr(t, "write outside ref", os.WriteFile(outsideRef, []byte(oid+"\n"), 0o600))

	t.Run("symref traversal rejected", func(t *testing.T) {
		gitDir := t.TempDir()
		relEscape, err := filepath.Rel(gitDir, outsideRef)
		testutil.FailErr(t, "rel escape", err)
		testutil.FailErr(t, "write traversal HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: "+filepath.ToSlash(relEscape)+"\n"), 0o644))
		if _, _, _, err := resolveHeadState(gitDir); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("resolveHeadState traversal err = %v, want ErrUnauthorizedGitTarget", err)
		}
		if got := resolveRefInGitDir(gitDir, filepath.ToSlash(relEscape)); got != "" {
			t.Fatalf("resolveRefInGitDir traversal = %q, want empty", got)
		}
	})

	t.Run("symlinked HEAD and oversized HEAD rejected", func(t *testing.T) {
		gitDir := t.TempDir()
		testutil.FailErr(t, "symlink HEAD", os.Symlink(outsideRef, filepath.Join(gitDir, "HEAD")))
		if _, _, _, err := resolveHeadState(gitDir); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("symlink HEAD err = %v, want ErrUnauthorizedGitTarget", err)
		}

		gitDir2 := t.TempDir()
		big := bytes.Repeat([]byte("a"), int(maxGitPointerBytes)+16)
		testutil.FailErr(t, "write oversized HEAD", os.WriteFile(filepath.Join(gitDir2, "HEAD"), big, 0o644))
		if _, _, _, err := resolveHeadState(gitDir2); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("oversized HEAD err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlinked loose ref and symref cycle rejected", func(t *testing.T) {
		gitDir := t.TempDir()
		testutil.FailErr(t, "mkdir refs/heads", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		testutil.FailErr(t, "symlink ref", os.Symlink(outsideRef, filepath.Join(gitDir, "refs", "heads", "main")))
		if _, _, _, err := resolveHeadState(gitDir); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("symlink ref err = %v, want ErrUnauthorizedGitTarget", err)
		}

		gitDir2 := t.TempDir()
		testutil.FailErr(t, "mkdir refs/heads", os.MkdirAll(filepath.Join(gitDir2, "refs", "heads"), 0o755))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir2, "HEAD"), []byte("ref: refs/heads/a\n"), 0o644))
		testutil.FailErr(t, "write cycle a", os.WriteFile(filepath.Join(gitDir2, "refs", "heads", "a"), []byte("ref: refs/heads/b\n"), 0o644))
		testutil.FailErr(t, "write cycle b", os.WriteFile(filepath.Join(gitDir2, "refs", "heads", "b"), []byte("ref: refs/heads/a\n"), 0o644))
		if _, _, _, err := resolveHeadState(gitDir2); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("symref cycle err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("valid symref chain resolves", func(t *testing.T) {
		gitDir := t.TempDir()
		testutil.FailErr(t, "mkdir refs/heads", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/alias\n"), 0o644))
		testutil.FailErr(t, "write alias", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "alias"), []byte("ref: refs/heads/main\n"), 0o644))
		testutil.FailErr(t, "write main", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(oid+"\n"), 0o644))
		sym, gotOID, detached, err := resolveHeadState(gitDir)
		testutil.FailErr(t, "resolve valid symref chain", err)
		if sym != "refs/heads/alias" || gotOID != oid || detached {
			t.Fatalf("got (%q, %q, %v), want (%q, %q, false)", sym, gotOID, detached, "refs/heads/alias", oid)
		}
	})
}

func TestCaptureMetadataRejectsSymlinkedCoreFilesAndOversizedInputs(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret\n"), 0o600))

	for _, name := range []string{"HEAD", "config", "packed-refs", "index"} {
		t.Run("symlinked "+name, func(t *testing.T) {
			layout := seedMinimalGitLayout(t, false)
			target := filepath.Join(layout.commonDir, name)
			_ = os.Remove(target)
			testutil.FailErr(t, "symlink "+name, os.Symlink(outside, target))
			if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir()); !errors.Is(err, ErrUnauthorizedGitTarget) {
				t.Fatalf("symlinked %s err = %v, want ErrUnauthorizedGitTarget", name, err)
			}
		})
	}

	t.Run("oversized HEAD rejected", func(t *testing.T) {
		layout := seedMinimalGitLayout(t, false)
		big := bytes.Repeat([]byte("a"), int(maxGitPointerBytes)+16)
		testutil.FailErr(t, "write oversized HEAD", os.WriteFile(filepath.Join(layout.gitDir, "HEAD"), big, 0o644))
		if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir()); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("oversized HEAD err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("symlinked copyMetadataTree root rejected", func(t *testing.T) {
		outsideDir := t.TempDir()
		linkSrc := filepath.Join(t.TempDir(), "logs-link")
		testutil.FailErr(t, "symlink logs root", os.Symlink(outsideDir, linkSrc))
		if err := copyMetadataTree(linkSrc, t.TempDir()); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("copyMetadataTree symlink root err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})
}

func TestStoreImportAndCopyRejectSymlinksAndEnforceBounds(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "secret.bin")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret-payload"), 0o600))

	t.Run("copyFileAtomicReadOnly rejects symlink and oversized input", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		link := filepath.Join(srcDir, "link")
		testutil.FailErr(t, "symlink src", os.Symlink(outside, link))
		if _, _, err := copyFileAtomicReadOnly(ctx, link, filepath.Join(dstDir, "out")); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("copyFileAtomicReadOnly symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}

		bigPath := filepath.Join(srcDir, "big")
		testutil.FailErr(t, "write big", os.WriteFile(bigPath, []byte("0123456789abcdef"), 0o644))
		srcRoot, err := os.OpenRoot(srcDir)
		testutil.FailErr(t, "open root", err)
		defer func() { _ = srcRoot.Close() }()
		if _, _, err := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, "big", filepath.Join(dstDir, "big-out"), 8); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("copyFileAtomicReadOnlyFromRoot oversized err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("importStoreLooseFromDir rejects symlinked loose object", func(t *testing.T) {
		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "open store", err)
		srcObj := t.TempDir()
		shard := filepath.Join(srcObj, "ab")
		testutil.FailErr(t, "mkdir shard", os.MkdirAll(shard, 0o755))
		testutil.FailErr(t, "symlink loose", os.Symlink(outside, filepath.Join(shard, strings.Repeat("c", 38))))
		metrics := &InitMetrics{}
		if _, err := importStoreLooseFromDir(ctx, store, srcObj, metrics, map[string]int64{}); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("importStoreLooseFromDir symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("importStorePacksFromDir rejects symlinked pack and idx", func(t *testing.T) {
		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "open store", err)
		srcObj := t.TempDir()
		packDir := filepath.Join(srcObj, "pack")
		testutil.FailErr(t, "mkdir pack", os.MkdirAll(packDir, 0o755))
		testutil.FailErr(t, "symlink pack", os.Symlink(outside, filepath.Join(packDir, "pack-"+strings.Repeat("a", 40)+".pack")))
		metrics := &InitMetrics{}
		if _, _, _, err := importStorePacksFromDir(ctx, store, srcObj, metrics); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("importStorePacksFromDir symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("parsePackIndexOIDs and listPackIndexOIDs reject symlinked idx", func(t *testing.T) {
		dir := t.TempDir()
		idxLink := filepath.Join(dir, "pack-test.idx")
		testutil.FailErr(t, "symlink idx", os.Symlink(outside, idxLink))
		if _, _, err := parsePackIndexOIDs(ctx, dir, idxLink); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("parsePackIndexOIDs symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
		if _, err := listPackIndexOIDs(ctx, dir, idxLink); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("listPackIndexOIDs symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})
}
