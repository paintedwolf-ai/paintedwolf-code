package declindex

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootFileOpenerInvalidPathsRefused(t *testing.T) {
	rootDir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(rootDir, "ok.go"), []byte("DECL function OK\n"), 0o600))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	invalidPaths := []string{
		"",
		"/",
		"/etc/passwd",
		"..",
		"../outside.go",
		"a/../b.go",
		"a/..",
		".",
		"./ok.go",
		"a/./b.go",
		"a//b.go",
		"a/",
		"ok.go\x00extra",
		"\x00",
	}

	checkMode := func(name string, opener *rootFileOpener) {
		t.Helper()
		for _, p := range invalidPaths {
			f, openErr := opener.Open(p)
			if f != nil {
				_ = f.Close()
			}
			if !errors.Is(openErr, os.ErrInvalid) {
				t.Fatalf("%s: Open(%q) err = %v, want os.ErrInvalid", name, p, openErr)
			}
		}
	}

	active := newRootFileOpener(osRoot)
	defer func() { _ = active.Close() }()
	checkMode("active", active)

	noFD := &rootFileOpener{osRoot: osRoot, rootFD: -1}
	checkMode("rootFD=-1", noFD)

	fb := newRootFileOpener(osRoot)
	defer func() { _ = fb.Close() }()
	fb.fallback.Store(true)
	checkMode("fallback=true", fb)
}

func TestRootFileOpenerAncestorAndLeafSymlinkRefused(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("single-call symlink-rejecting openat/openat2 is darwin/linux specific")
	}

	rootDir := t.TempDir()
	outsideDir := t.TempDir()

	realDir := filepath.Join(rootDir, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o700))
	realFile := filepath.Join(realDir, "a.go")
	content := []byte("DECL function Alpha\n")
	testutil.FailErr(t, "write real/a.go", os.WriteFile(realFile, content, 0o600))

	outsideFile := filepath.Join(outsideDir, "secret.go")
	testutil.FailErr(t, "write outside/secret.go", os.WriteFile(outsideFile, []byte("DECL function Secret\n"), 0o600))

	// Ancestor symlinks: one relative pointing inside root (so osRoot.Lstat
	// follows it and opener.Open must catch it via O_NOFOLLOW_ANY / RESOLVE_NO_SYMLINKS),
	// and one pointing outside root.
	testutil.FailErr(t, "symlink internal ancestor", os.Symlink("real", filepath.Join(rootDir, "link_in")))
	testutil.FailErr(t, "symlink outside ancestor", os.Symlink(outsideDir, filepath.Join(rootDir, "link_out")))
	// Leaf symlinks: one relative pointing inside root, one pointing outside root.
	testutil.FailErr(t, "symlink internal leaf", os.Symlink("real/a.go", filepath.Join(rootDir, "leaf_in.go")))
	testutil.FailErr(t, "symlink outside leaf", os.Symlink(outsideFile, filepath.Join(rootDir, "leaf_out.go")))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()
	if opener.rootFD < 0 {
		t.Fatalf("expected active rootFD on %s, got %d", runtime.GOOS, opener.rootFD)
	}

	for _, rel := range []string{"link_in/a.go", "link_out/secret.go", "leaf_in.go", "leaf_out.go"} {
		f, openErr := opener.Open(rel)
		if f != nil {
			_ = f.Close()
		}
		if openErr == nil {
			t.Fatalf("Open(%q) succeeded, want symlink rejection", rel)
		}
		if !isSymlinkOrEscapeErr(openErr) {
			t.Fatalf("Open(%q) err = %v, want ELOOP/EXDEV", rel, openErr)
		}
	}
	if opener.fallback.Load() {
		t.Fatalf("opener unexpectedly fell back to osRoot.Open on %s", runtime.GOOS)
	}

	mgr := NewManager(Host{})
	ext := &testVersionedExtractor{version: "v1"}

	// scanOneFile must refuse both ancestor-symlink and leaf-symlink paths.
	for _, rel := range []string{"link_in/a.go", "leaf_in.go", "link_out/secret.go", "leaf_out.go"} {
		u := scanOneFile(context.Background(), persistedRows{osRoot: osRoot, opener: opener, stampOf: mgr.stampOf, floorOf: mgr.changeFloor, maxBytes: maxDeclarationFileBytes}, DiscoveredFile{Path: rel}, ext, 1, 1)
		if u.state != DeclarationStateError {
			t.Fatalf("scanOneFile(%q) state = %q, want %q", rel, u.state, DeclarationStateError)
		}
	}

	// recheckFileBeforePublish must report symlink_or_nonregular when an ancestor
	// directory is replaced by a symlink pointing to the same inode inside root.
	realInfo, err := os.Lstat(realFile)
	testutil.FailErr(t, "lstat real/a.go", err)
	ancestorUpdate := fileUpdate{
		path:       "link_in/a.go",
		state:      DeclarationStateComplete,
		openedInfo: realInfo,
		readBytes:  int64(len(content)),
	}
	reason, recErr := recheckFileBeforePublish(osRoot, opener, ancestorUpdate, mgr.stampOf, maxDeclarationFileBytes)
	if reason != "symlink_or_nonregular" || recErr == nil {
		t.Fatalf("recheckFileBeforePublish(ancestor symlink) = (%q, %v), want (symlink_or_nonregular, non-nil)", reason, recErr)
	}

	// recheckFileBeforePublish must report symlink_or_nonregular when a leaf file
	// is replaced by a symlink.
	leafUpdate := fileUpdate{
		path:       "leaf_in.go",
		state:      DeclarationStateComplete,
		openedInfo: realInfo,
		readBytes:  int64(len(content)),
	}
	reason, recErr = recheckFileBeforePublish(osRoot, opener, leafUpdate, mgr.stampOf, maxDeclarationFileBytes)
	if reason != "symlink_or_nonregular" || recErr == nil {
		t.Fatalf("recheckFileBeforePublish(leaf symlink) = (%q, %v), want (symlink_or_nonregular, non-nil)", reason, recErr)
	}
}

func TestRootFileOpenerRevokedPermissionAndSameInodeEdit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX chmod 0000 semantics")
	}

	rootDir := t.TempDir()
	permRel := "perm.go"
	permAbs := filepath.Join(rootDir, permRel)
	permContent := []byte("DECL function Perm\n")
	testutil.FailErr(t, "write perm.go", os.WriteFile(permAbs, permContent, 0o600))
	t.Cleanup(func() { _ = os.Chmod(permAbs, 0o600) })

	editRel := "edit.go"
	editAbs := filepath.Join(rootDir, editRel)
	editContent := []byte("DECL function Edit\n")
	testutil.FailErr(t, "write edit.go", os.WriteFile(editAbs, editContent, 0o600))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	mgr := NewManager(Host{})

	// 1. Revoked read permission -> permission_denied in recheckFileBeforePublish.
	if os.Geteuid() != 0 {
		permInfo, lstatErr := os.Lstat(permAbs)
		testutil.FailErr(t, "lstat perm.go", lstatErr)
		testutil.FailErr(t, "chmod 0000 perm.go", os.Chmod(permAbs, 0o000))

		if f, openErr := opener.Open(permRel); !errors.Is(openErr, os.ErrPermission) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("Open(chmod 0000) err = %v, want os.ErrPermission", openErr)
		}
		reason, recErr := recheckFileBeforePublish(osRoot, opener, fileUpdate{
			path:       permRel,
			state:      DeclarationStateComplete,
			openedInfo: permInfo,
			readBytes:  int64(len(permContent)),
		}, mgr.stampOf, maxDeclarationFileBytes)
		if reason != "permission_denied" || !errors.Is(recErr, os.ErrPermission) {
			t.Fatalf("recheckFileBeforePublish(chmod 0000) = (%q, %v), want (permission_denied, os.ErrPermission)", reason, recErr)
		}
		testutil.FailErr(t, "restore perm.go mode", os.Chmod(permAbs, 0o600))
	}

	// 2. Same-inode edit (mtime/content change) -> concurrent_modification.
	editInfo, err := os.Lstat(editAbs)
	testutil.FailErr(t, "lstat edit.go", err)
	future := editInfo.ModTime().Add(3 * time.Second)
	testutil.FailErr(t, "chtimes edit.go", os.Chtimes(editAbs, future, future))

	reason, recErr := recheckFileBeforePublish(osRoot, opener, fileUpdate{
		path:       editRel,
		state:      DeclarationStateComplete,
		openedInfo: editInfo,
		readBytes:  int64(len(editContent)),
	}, mgr.stampOf, maxDeclarationFileBytes)
	if reason != "concurrent_modification" || recErr == nil {
		t.Fatalf("recheckFileBeforePublish(same-inode chtimes) = (%q, %v), want (concurrent_modification, non-nil)", reason, recErr)
	}
}

func TestRootFileOpenerParityAndFallbackModes(t *testing.T) {
	rootDir := t.TempDir()
	subDir := filepath.Join(rootDir, "pkg", "sub")
	testutil.FailErr(t, "mkdir pkg/sub", os.MkdirAll(subDir, 0o700))

	regRel := "pkg/sub/file.go"
	regAbs := filepath.Join(rootDir, filepath.FromSlash(regRel))
	wantBytes := []byte("DECL function Parity\n")
	testutil.FailErr(t, "write regular file", os.WriteFile(regAbs, wantBytes, 0o600))

	noPermRel := "pkg/sub/noperm.go"
	noPermAbs := filepath.Join(rootDir, filepath.FromSlash(noPermRel))
	testutil.FailErr(t, "write noperm file", os.WriteFile(noPermAbs, []byte("DECL function Hidden\n"), 0o600))
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		testutil.FailErr(t, "chmod 0000 noperm", os.Chmod(noPermAbs, 0o000))
		t.Cleanup(func() { _ = os.Chmod(noPermAbs, 0o600) })
	}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "ext.go")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("DECL function Ext\n"), 0o600))
	testutil.FailErr(t, "symlink escape", os.Symlink(outsideFile, filepath.Join(rootDir, "escape.go")))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	active := newRootFileOpener(osRoot)
	defer func() { _ = active.Close() }()

	noFD := &rootFileOpener{osRoot: osRoot, rootFD: -1}

	fallbackFlag := newRootFileOpener(osRoot)
	defer func() { _ = fallbackFlag.Close() }()
	fallbackFlag.fallback.Store(true)

	modes := []struct {
		name   string
		opener *rootFileOpener
	}{
		{"active", active},
		{"rootFD=-1", noFD},
		{"fallback=true", fallbackFlag},
	}

	// Reference open via osRoot.Open.
	refFile, err := osRoot.Open(regRel)
	testutil.FailErr(t, "osRoot.Open regular", err)
	refInfo, err := refFile.Stat()
	testutil.FailErr(t, "refFile.Stat", err)
	refData, err := io.ReadAll(refFile)
	_ = refFile.Close()
	testutil.FailErr(t, "read refFile", err)

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			// Regular file parity: exact same content and os.SameFile identity.
			f, openErr := tc.opener.Open(regRel)
			testutil.FailErr(t, "Open regular", openErr)
			gotInfo, statErr := f.Stat()
			gotData, readErr := io.ReadAll(f)
			_ = f.Close()
			testutil.FailErr(t, "Stat regular", statErr)
			testutil.FailErr(t, "Read regular", readErr)
			if string(gotData) != string(refData) {
				t.Fatalf("content = %q, want %q", gotData, refData)
			}
			if !os.SameFile(refInfo, gotInfo) {
				t.Fatalf("os.SameFile mismatch between osRoot.Open and %s", tc.name)
			}

			// Missing file parity: os.ErrNotExist.
			_, refMissErr := osRoot.Open("pkg/sub/missing.go")
			fMiss, gotMissErr := tc.opener.Open("pkg/sub/missing.go")
			if fMiss != nil {
				_ = fMiss.Close()
			}
			if !errors.Is(refMissErr, os.ErrNotExist) || !errors.Is(gotMissErr, os.ErrNotExist) {
				t.Fatalf("missing err parity: osRoot=%v %s=%v", refMissErr, tc.name, gotMissErr)
			}

			// Escaping symlink parity: both refuse.
			_, refLinkErr := osRoot.Open("escape.go")
			fLink, gotLinkErr := tc.opener.Open("escape.go")
			if fLink != nil {
				_ = fLink.Close()
			}
			if refLinkErr == nil || gotLinkErr == nil {
				t.Fatalf("escaping symlink parity: osRoot=%v %s=%v, want both non-nil", refLinkErr, tc.name, gotLinkErr)
			}

			// Permission denied parity.
			if runtime.GOOS != "windows" && os.Geteuid() != 0 {
				_, refPermErr := osRoot.Open(noPermRel)
				fPerm, gotPermErr := tc.opener.Open(noPermRel)
				if fPerm != nil {
					_ = fPerm.Close()
				}
				if !errors.Is(refPermErr, os.ErrPermission) || !errors.Is(gotPermErr, os.ErrPermission) {
					t.Fatalf("permission err parity: osRoot=%v %s=%v", refPermErr, tc.name, gotPermErr)
				}
			}

			// End-to-end scanOneFile + recheckFileBeforePublish under each mode.
			mgr := NewManager(Host{})
			ext := &testVersionedExtractor{version: "v1"}
			u := scanOneFile(context.Background(), persistedRows{osRoot: osRoot, opener: tc.opener, stampOf: mgr.stampOf, floorOf: mgr.changeFloor, maxBytes: maxDeclarationFileBytes}, DiscoveredFile{Path: regRel}, ext, 1, 1)
			if u.state != DeclarationStateComplete || len(u.rows) != 1 || u.rows[0].Name != "Parity" {
				t.Fatalf("scanOneFile(%s) = %+v", tc.name, u)
			}
			if reason, recErr := recheckFileBeforePublish(osRoot, tc.opener, u, mgr.stampOf, maxDeclarationFileBytes); reason != "" || recErr != nil {
				t.Fatalf("recheckFileBeforePublish(%s) = (%q, %v), want (\"\", nil)", tc.name, reason, recErr)
			}
		})
	}

	// Verify active mode on darwin/linux stayed on the fast path without falling back.
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && active.fallback.Load() {
		t.Fatalf("active opener unexpectedly fell back to osRoot.Open on %s", runtime.GOOS)
	}

	// Verify Close() is idempotent and does not error on second call.
	testutil.FailErr(t, "first Close", active.Close())
	testutil.FailErr(t, "second Close", active.Close())
}

func TestRootFileOpenerExecuteOnlyRootFallback(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || os.Geteuid() == 0 {
		t.Skip("execute-only directory test requires non-root darwin/linux")
	}

	rootDir := t.TempDir()
	fileAbs := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write a.go", os.WriteFile(fileAbs, []byte("DECL function ExecOnly\n"), 0o600))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	// Revoke read permission on the root directory after os.OpenRoot so
	// osRoot.Open(".") fails with EACCES and initRootFD must exercise its
	// O_SEARCH (Darwin) / O_PATH (Linux) path without requiring dir read perm.
	testutil.FailErr(t, "chmod 0100 root", os.Chmod(rootDir, 0o100))
	t.Cleanup(func() { _ = os.Chmod(rootDir, 0o700) })

	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()
	if opener.rootFD < 0 {
		t.Fatalf("expected O_SEARCH/O_PATH rootFD on execute-only root, got %d", opener.rootFD)
	}

	f, err := opener.Open("a.go")
	testutil.FailErr(t, "Open a.go under execute-only root", err)
	data, readErr := io.ReadAll(f)
	_ = f.Close()
	testutil.FailErr(t, "read a.go", readErr)
	if string(data) != "DECL function ExecOnly\n" {
		t.Fatalf("content = %q, want DECL function ExecOnly\\n", data)
	}
}
