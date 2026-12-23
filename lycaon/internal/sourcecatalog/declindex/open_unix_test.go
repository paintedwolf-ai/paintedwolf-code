//go:build darwin || linux

package declindex

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootFileOpenerAncestorAndLeafSymlinkRefused(t *testing.T) {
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

func TestRootFileOpenerExecuteOnlyRootFallback(t *testing.T) {
	rootDir := t.TempDir()
	fileAbs := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write a.go", os.WriteFile(fileAbs, []byte("DECL function ExecOnly\n"), 0o600))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	// Revoke read permission on the root directory after os.OpenRoot so
	// osRoot.Open(".") fails with EACCES on non-root hosts and initRootFD
	// exercises its O_SEARCH (Darwin) / O_PATH (Linux) path.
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
		t.Fatalf("data = %q, want %q", data, "DECL function ExecOnly\n")
	}

	// Also exercise initRootSearchFD directly so privileged (root) hosts that
	// bypass chmod 0100 on osRoot.Open(".") still prove the O_SEARCH/O_PATH path.
	searchOpener := &rootFileOpener{osRoot: osRoot, rootFD: -1}
	searchOpener.initRootSearchFD()
	defer func() { _ = searchOpener.Close() }()
	if searchOpener.rootFD < 0 {
		t.Fatalf("initRootSearchFD() rootFD = %d, want >= 0", searchOpener.rootFD)
	}
	sf, sErr := searchOpener.Open("a.go")
	testutil.FailErr(t, "searchOpener.Open a.go", sErr)
	sData, sReadErr := io.ReadAll(sf)
	_ = sf.Close()
	testutil.FailErr(t, "read searchOpener a.go", sReadErr)
	if string(sData) != "DECL function ExecOnly\n" {
		t.Fatalf("searchOpener data = %q, want %q", sData, "DECL function ExecOnly\n")
	}
}
