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

func TestRootFileOpenerRevokedPermissionAndSameInodeEdit(t *testing.T) {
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
	// On non-root Unix, chmod 0000 enforces kernel EACCES on both opener.Open
	// and recheckFileBeforePublish. On privileged hosts or Windows where
	// chmod 0000 does not deny osRoot.Open, inject os.ErrPermission through
	// opener.beforeOpen so permission refusal classification stays covered.
	permInfo, lstatErr := os.Lstat(permAbs)
	testutil.FailErr(t, "lstat perm.go", lstatErr)
	testutil.FailErr(t, "chmod 0000 perm.go", os.Chmod(permAbs, 0o000))
	probeFile, probeErr := osRoot.Open(permRel)
	if probeFile != nil {
		_ = probeFile.Close()
	}
	if errors.Is(probeErr, os.ErrPermission) {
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
	} else {
		testutil.FailErr(t, "restore perm.go mode before injected check", os.Chmod(permAbs, 0o600))
		permInfo, lstatErr = os.Lstat(permAbs)
		testutil.FailErr(t, "re-lstat perm.go", lstatErr)
		opener.beforeOpen = func(fsPath string) error {
			if fsPath == permRel {
				return &os.PathError{Op: "open", Path: fsPath, Err: os.ErrPermission}
			}
			return nil
		}
		reason, recErr := recheckFileBeforePublish(osRoot, opener, fileUpdate{
			path:       permRel,
			state:      DeclarationStateComplete,
			openedInfo: permInfo,
			readBytes:  int64(len(permContent)),
		}, mgr.stampOf, maxDeclarationFileBytes)
		opener.beforeOpen = nil
		if reason != "permission_denied" || !errors.Is(recErr, os.ErrPermission) {
			t.Fatalf("recheckFileBeforePublish(injected permission) = (%q, %v), want (permission_denied, os.ErrPermission)", reason, recErr)
		}
	}
	testutil.FailErr(t, "restore perm.go mode", os.Chmod(permAbs, 0o600))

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
	testutil.FailErr(t, "chmod 0000 noperm", os.Chmod(noPermAbs, 0o000))
	t.Cleanup(func() { _ = os.Chmod(noPermAbs, 0o600) })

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

			// Permission denied parity: match osRoot.Open on both non-root and privileged hosts.
			refPermFile, refPermErr := osRoot.Open(noPermRel)
			if refPermFile != nil {
				_ = refPermFile.Close()
			}
			fPerm, gotPermErr := tc.opener.Open(noPermRel)
			if fPerm != nil {
				_ = fPerm.Close()
			}
			if errors.Is(refPermErr, os.ErrPermission) {
				if !errors.Is(gotPermErr, os.ErrPermission) {
					t.Fatalf("permission err parity: osRoot=%v %s=%v", refPermErr, tc.name, gotPermErr)
				}
			} else if refPermErr == nil && gotPermErr != nil {
				t.Fatalf("privileged open parity: osRoot=nil %s=%v", tc.name, gotPermErr)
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
