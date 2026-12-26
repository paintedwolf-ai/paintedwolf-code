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
	"github.com/lycaon/lycaon/internal/testutil/gittest"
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
			if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir(), MountedWorktree); !errors.Is(err, ErrUnauthorizedGitTarget) {
				t.Fatalf("symlinked %s err = %v, want ErrUnauthorizedGitTarget", name, err)
			}
		})
	}

	t.Run("oversized HEAD rejected", func(t *testing.T) {
		layout := seedMinimalGitLayout(t, false)
		big := bytes.Repeat([]byte("a"), int(maxGitPointerBytes)+16)
		testutil.FailErr(t, "write oversized HEAD", os.WriteFile(filepath.Join(layout.gitDir, "HEAD"), big, 0o644))
		if _, _, err := copyAndDigestCapturedMetadataToStage(layout, t.TempDir(), MountedWorktree); !errors.Is(err, ErrUnauthorizedGitTarget) {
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

	t.Run("copyFileAtomicReadOnlyFromRoot rejects symlink and oversized input", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		link := filepath.Join(srcDir, "link")
		testutil.FailErr(t, "symlink src", os.Symlink(outside, link))
		srcRoot, err := os.OpenRoot(srcDir)
		testutil.FailErr(t, "open root", err)
		defer func() { _ = srcRoot.Close() }()
		if _, _, err := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, "link", filepath.Join(dstDir, "out")); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("copyFileAtomicReadOnlyFromRoot symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}

		bigPath := filepath.Join(srcDir, "big")
		bigFile, err := os.OpenFile(bigPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		testutil.FailErr(t, "create sparse big", err)
		err = bigFile.Truncate(maxStoreObjectBytes + 1)
		closeErr := bigFile.Close()
		testutil.FailErr(t, "close sparse big", closeErr)
		testutil.FailErr(t, "truncate sparse big", err)
		bigOut := filepath.Join(dstDir, "big-out")
		n, published, err := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, "big", bigOut)
		if !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("copyFileAtomicReadOnlyFromRoot oversized err = %v, want ErrUnauthorizedGitTarget", err)
		}
		if n != 0 || published {
			t.Fatalf("copyFileAtomicReadOnlyFromRoot oversized returned n=%d published=%v, want 0/false", n, published)
		}
		if _, statErr := os.Lstat(bigOut); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("oversized destination lstat err = %v, want os.ErrNotExist", statErr)
		}
	})

	t.Run("importStoreLooseFromRoot rejects symlinked loose object", func(t *testing.T) {
		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "open store", err)
		srcObj := t.TempDir()
		shard := filepath.Join(srcObj, "ab")
		testutil.FailErr(t, "mkdir shard", os.MkdirAll(shard, 0o755))
		testutil.FailErr(t, "symlink loose", os.Symlink(outside, filepath.Join(shard, strings.Repeat("c", 38))))
		srcRoot, exists, err := openHostObjectRoot(srcObj)
		testutil.FailErr(t, "open host object root", err)
		if !exists {
			t.Fatal("openHostObjectRoot returned exists=false for temp objects dir")
		}
		defer func() { _ = srcRoot.Close() }()
		metrics := &InitMetrics{}
		if _, err := importStoreLooseFromRoot(ctx, store, srcRoot, metrics, map[string]int64{}); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("importStoreLooseFromRoot symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("importStorePacksFromRoot rejects symlinked pack and idx", func(t *testing.T) {
		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "open store", err)
		srcObj := t.TempDir()
		packDir := filepath.Join(srcObj, "pack")
		testutil.FailErr(t, "mkdir pack", os.MkdirAll(packDir, 0o755))
		testutil.FailErr(t, "symlink pack", os.Symlink(outside, filepath.Join(packDir, "pack-"+strings.Repeat("a", 40)+".pack")))
		srcRoot, exists, err := openHostObjectRoot(srcObj)
		testutil.FailErr(t, "open host object root", err)
		if !exists {
			t.Fatal("openHostObjectRoot returned exists=false for temp objects dir")
		}
		defer func() { _ = srcRoot.Close() }()
		metrics := &InitMetrics{}
		if _, _, _, err := importStorePacksFromRoot(ctx, store, srcRoot, metrics); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("importStorePacksFromRoot symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})

	t.Run("parsePackIndexOIDsFromRoot rejects symlinked idx", func(t *testing.T) {
		dir := t.TempDir()
		packDir := filepath.Join(dir, "pack")
		testutil.FailErr(t, "mkdir pack", os.MkdirAll(packDir, 0o755))
		idxLink := filepath.Join(packDir, "pack-test.idx")
		testutil.FailErr(t, "symlink idx", os.Symlink(outside, idxLink))
		objRoot, err := os.OpenRoot(dir)
		testutil.FailErr(t, "open obj root", err)
		defer func() { _ = objRoot.Close() }()
		if _, _, err := parsePackIndexOIDsFromRoot(ctx, dir, objRoot, filepath.Join("pack", "pack-test.idx")); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("parsePackIndexOIDsFromRoot symlink err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})
}

func TestCaptureCheckpointRefusalLeaksNoLeaseAndRetriesCleanly(t *testing.T) {
	ctx := context.Background()
	trunk := t.TempDir()
	gittest.Init(t, trunk)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(trunk, "a.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, trunk, "initial")

	backingDir := t.TempDir()
	mgr, err := NewManager(ManagerConfig{BackingDir: backingDir})
	testutil.FailErr(t, "new manager", err)

	const viewID = "view-cp-retry"
	_ = newMountedViewWithManager(t, mgr, viewID, trunk)

	view, err := getManagedView(mgr, viewID)
	testutil.FailErr(t, "get managed view", err)
	testutil.FailErr(t, "init view repo", ensureViewRepoInitialized(ctx, mgr, view, "."))

	view.mu.Lock()
	privGitDir := view.repos["."].privateGitDir
	view.mu.Unlock()

	cfgPath := filepath.Join(privGitDir, "config")
	origCfg, err := os.ReadFile(cfgPath)
	testutil.FailErr(t, "read orig config", err)

	outside := filepath.Join(t.TempDir(), "secret.cfg")
	testutil.FailErr(t, "write outside cfg", os.WriteFile(outside, []byte("[core]\n"), 0o600))
	testutil.FailErr(t, "remove config", os.Remove(cfgPath))
	testutil.FailErr(t, "symlink config", os.Symlink(outside, cfgPath))

	leasesBefore := mgr.store.ActiveLeases()
	if _, err := mgr.CaptureCheckpointGitState(ctx, viewID, "cp-1"); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("CaptureCheckpointGitState symlink config err = %v, want ErrUnauthorizedGitTarget", err)
	}
	if got := mgr.store.ActiveLeases(); got != leasesBefore {
		t.Fatalf("active leases after refused checkpoint = %d, want %d (leaked lease)", got, leasesBefore)
	}

	testutil.FailErr(t, "remove symlink config", os.Remove(cfgPath))
	testutil.FailErr(t, "restore config", os.WriteFile(cfgPath, origCfg, 0o644))

	cp, err := mgr.CaptureCheckpointGitState(ctx, viewID, "cp-1")
	testutil.FailErr(t, "retry CaptureCheckpointGitState", err)
	if cp == nil || cp.Artifact.LeaseID == "" {
		t.Fatalf("expected valid checkpoint with lease after retry, got %+v", cp)
	}
	if got := mgr.store.ActiveLeases(); got != leasesBefore+1 {
		t.Fatalf("active leases after retry = %d, want %d", got, leasesBefore+1)
	}
}

func TestAuthorizedObjectRootRejectsDirectorySubstitutionBetweenDiscoveryAndImport(t *testing.T) {
	ctx := context.Background()
	trunk := t.TempDir()
	gittest.Init(t, trunk)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(trunk, "a.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, trunk, "initial")

	layout, err := resolveSourceRepoLayout(trunk, ".", nil, nil)
	testutil.FailErr(t, "resolveSourceRepoLayout", err)
	if len(layout.authorizedObjects) != 1 || layout.authorizedObjects[0].info == nil {
		t.Fatalf("expected discovery-anchored object dir identity, got %+v", layout.authorizedObjects)
	}

	origObj := layout.authorizedObjects[0].path
	movedObj := origObj + ".moved"
	testutil.FailErr(t, "move original objects dir", os.Rename(origObj, movedObj))
	testutil.FailErr(t, "create substituted objects dir", os.MkdirAll(origObj, 0o755))

	store, err := NewRetainedObjectStore(t.TempDir())
	testutil.FailErr(t, "new store", err)
	if _, _, err := importRepositoryObjectsAuthorized(ctx, store, layout.authorizedObjects, nil); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("importRepositoryObjectsAuthorized after directory substitution err = %v, want ErrUnauthorizedGitTarget", err)
	}
}

func TestAbsentObjectDirAtDiscoveryNotImportedAndNilIdentityRefused(t *testing.T) {
	ctx := context.Background()

	t.Run("missing primary objects dir is omitted and not imported if created later", func(t *testing.T) {
		commonDir := t.TempDir()
		dirs, err := collectAuthorizedObjectDirs(commonDir, commonDir, []string{commonDir}, nil)
		testutil.FailErr(t, "collectAuthorizedObjectDirs missing primary", err)
		if len(dirs) != 0 {
			t.Fatalf("expected 0 authorized dirs when objects absent, got %+v", dirs)
		}
		lateObj := filepath.Join(commonDir, "objects", "ab")
		testutil.FailErr(t, "create late objects", os.MkdirAll(lateObj, 0o755))
		testutil.FailErr(t, "write late loose object", os.WriteFile(filepath.Join(lateObj, strings.Repeat("c", 38)), []byte("late"), 0o644))

		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "new store", err)
		metrics, _, err := importRepositoryObjectsAuthorized(ctx, store, dirs, nil)
		testutil.FailErr(t, "import empty authorized list", err)
		if metrics.ObjectsImported != 0 {
			t.Fatalf("expected 0 imported objects, got %d", metrics.ObjectsImported)
		}
	})

	t.Run("missing alternate dir is omitted and not imported if created later", func(t *testing.T) {
		base := canonicalCleanPath(t.TempDir())
		commonDir := filepath.Join(base, "repo", ".git")
		missingAlt := filepath.Join(base, "late-alt")
		testutil.FailErr(t, "mkdir objects/info", os.MkdirAll(filepath.Join(commonDir, "objects", "info"), 0o755))
		testutil.FailErr(t, "write alternates", os.WriteFile(filepath.Join(commonDir, "objects", "info", "alternates"), []byte(missingAlt+"\n"), 0o644))

		dirs, err := collectAuthorizedObjectDirs(commonDir, commonDir, []string{base}, nil)
		testutil.FailErr(t, "collectAuthorizedObjectDirs missing alternate", err)
		if len(dirs) != 1 || dirs[0].path != filepath.Join(commonDir, "objects") {
			t.Fatalf("expected only primary objects dir, got %+v", dirs)
		}
		lateShard := filepath.Join(missingAlt, "de")
		testutil.FailErr(t, "create late alternate", os.MkdirAll(lateShard, 0o755))
		testutil.FailErr(t, "write late alt object", os.WriteFile(filepath.Join(lateShard, strings.Repeat("f", 38)), []byte("late-alt"), 0o644))

		store, err := NewRetainedObjectStore(t.TempDir())
		testutil.FailErr(t, "new store", err)
		metrics, _, err := importRepositoryObjectsAuthorized(ctx, store, dirs, nil)
		testutil.FailErr(t, "import authorized dirs", err)
		if metrics.ObjectsImported != 0 {
			t.Fatalf("expected 0 imported objects from late alternate, got %d", metrics.ObjectsImported)
		}
	})

	t.Run("openAuthorizedObjectRoot refuses nil identity", func(t *testing.T) {
		existing := t.TempDir()
		if _, err := openAuthorizedObjectRoot(authorizedObjectDir{path: existing, info: nil}); !errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("openAuthorizedObjectRoot nil info err = %v, want ErrUnauthorizedGitTarget", err)
		}
	})
}
