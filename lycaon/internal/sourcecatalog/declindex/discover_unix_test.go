//go:build darwin || linux

package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDiscoverFilesFromRootFIFOReplacesFolderReturnsIncompleteWithoutBlocking(t *testing.T) {
	t.Run("fifo_at_start_folder", func(t *testing.T) {
		rootDir := t.TempDir()
		subAbs := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "mkdir sub", os.Mkdir(subAbs, 0o700))

		osRoot, err := os.OpenRoot(rootDir)
		testutil.FailErr(t, "OpenRoot", err)
		defer func() { _ = osRoot.Close() }()

		opener := newRootFileOpener(osRoot)
		defer func() { _ = opener.Close() }()

		var replaced bool
		opener.beforeOpenDir = func(dirRel string) error {
			if dirRel != "sub" || replaced {
				return nil
			}
			replaced = true
			testutil.FailErr(t, "remove sub", os.Remove(subAbs))
			testutil.FailErr(t, "mkfifo sub", unix.Mkfifo(subAbs, 0o600))
			return nil
		}

		mgr := NewManager(Host{})
		found, err := discoverFilesFromRoot(
			context.Background(), osRoot, opener, "sub", mgr.admission(Query{}), mgr.stampOf, false,
		)
		testutil.FailErr(t, "discoverFilesFromRoot", err)
		if !replaced {
			t.Fatal("expected beforeOpenDir hook to replace start folder with FIFO")
		}
		if len(found.files) != 0 || !found.incomplete || !slices.Contains(found.reasons, ReasonDiscoveryError) || len(found.errors) == 0 {
			t.Fatalf("got (files=%d, incomplete=%v, reasons=%v, errs=%+v), want incomplete with discovery_error", len(found.files), found.incomplete, found.reasons, found.errors)
		}
	})

	t.Run("fifo_at_parent_during_listing_spelling", func(t *testing.T) {
		rootDir := t.TempDir()
		subAbs := filepath.Join(rootDir, "sub")
		fileAbs := filepath.Join(subAbs, "a.go")
		testutil.FailErr(t, "mkdir sub", os.Mkdir(subAbs, 0o700))
		testutil.FailErr(t, "write a.go", os.WriteFile(fileAbs, []byte("package a\n"), 0o600))

		osRoot, err := os.OpenRoot(rootDir)
		testutil.FailErr(t, "OpenRoot", err)
		defer func() { _ = osRoot.Close() }()

		opener := newRootFileOpener(osRoot)
		defer func() { _ = opener.Close() }()

		var replaced bool
		opener.beforeOpenDir = func(dirRel string) error {
			if dirRel != "sub" || replaced {
				return nil
			}
			replaced = true
			testutil.FailErr(t, "remove sub tree", os.RemoveAll(subAbs))
			testutil.FailErr(t, "mkfifo sub", unix.Mkfifo(subAbs, 0o600))
			return nil
		}

		mgr := NewManager(Host{})
		found, err := discoverFilesFromRoot(
			context.Background(), osRoot, opener, "sub/a.go", mgr.admission(Query{}), mgr.stampOf, false,
		)
		testutil.FailErr(t, "discoverFilesFromRoot", err)
		if !replaced {
			t.Fatal("expected beforeOpenDir hook to replace parent folder with FIFO")
		}
		if len(found.files) != 0 || !found.incomplete || !slices.Contains(found.reasons, ReasonDiscoveryError) || len(found.errors) == 0 {
			t.Fatalf("got (files=%d, incomplete=%v, reasons=%v, errs=%+v), want incomplete with discovery_error", len(found.files), found.incomplete, found.reasons, found.errors)
		}
	})

	t.Run("fifo_further_down", func(t *testing.T) {
		rootDir := t.TempDir()
		nestedAbs := filepath.Join(rootDir, "sub", "nested")
		testutil.FailErr(t, "mkdir nested", os.MkdirAll(nestedAbs, 0o700))
		testutil.FailErr(t, "write root.go", os.WriteFile(filepath.Join(rootDir, "root.go"), []byte("package main\n"), 0o600))

		osRoot, err := os.OpenRoot(rootDir)
		testutil.FailErr(t, "OpenRoot", err)
		defer func() { _ = osRoot.Close() }()

		opener := newRootFileOpener(osRoot)
		defer func() { _ = opener.Close() }()

		var replaced bool
		opener.beforeOpenDir = func(dirRel string) error {
			if dirRel != "sub/nested" || replaced {
				return nil
			}
			replaced = true
			testutil.FailErr(t, "remove nested", os.Remove(nestedAbs))
			testutil.FailErr(t, "mkfifo nested", unix.Mkfifo(nestedAbs, 0o600))
			return nil
		}

		mgr := NewManager(Host{})
		found, err := discoverFilesFromRoot(
			context.Background(), osRoot, opener, ".", mgr.admission(Query{}), mgr.stampOf, false,
		)
		testutil.FailErr(t, "discoverFilesFromRoot", err)
		if !replaced {
			t.Fatal("expected beforeOpenDir hook to replace nested folder with FIFO")
		}
		if !found.incomplete || !slices.Contains(found.reasons, ReasonDiscoveryError) || len(found.errors) == 0 || found.errors[0].Path != "sub/nested" {
			t.Fatalf("got (incomplete=%v, reasons=%v, errs=%+v), want incomplete with discovery_error on sub/nested", found.incomplete, found.reasons, found.errors)
		}
	})
}

func TestDiscoverFilesFromRootUnlistableParentFolderReportsIncomplete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses execute-only directory permissions")
	}

	rootDir := t.TempDir()
	subAbs := filepath.Join(rootDir, "sub")
	fileAbs := filepath.Join(subAbs, "a.go")
	testutil.FailErr(t, "mkdir sub", os.Mkdir(subAbs, 0o700))
	testutil.FailErr(t, "write a.go", os.WriteFile(fileAbs, []byte("DECL function HiddenByParent\n"), 0o600))
	testutil.FailErr(t, "chmod sub 0111", os.Chmod(subAbs, 0o111))
	t.Cleanup(func() { _ = os.Chmod(subAbs, 0o700) })

	mgr := newTestManager(t)
	ext := &testVersionedExtractor{version: "v1"}
	res, err := mgr.Enumerate(context.Background(), "p1|r1", Query{
		ProjectID:     "p1",
		RootID:        "r1",
		RootPath:      rootDir,
		SubtreePrefix: "sub/a.go",
		Scope:         Scope{},
		Extractor:     ext,
		Admits:        func(rel string) bool { return rel == "sub/a.go" },
	})
	testutil.FailErr(t, "Enumerate", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, ReasonPermissionDenied) {
		t.Fatalf("Enumerate on file inside execute-only folder = (incomplete=%v, reasons=%v, errs=%+v), want incomplete with permission_denied", res.Incomplete, res.IncompleteReasons, res.Errors)
	}
}

func TestOpenNoFollowDirectoryRejectsSymlinksAndTraversal(t *testing.T) {
	rootDir := t.TempDir()
	realDir := filepath.Join(rootDir, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(filepath.Join(realDir, "child"), 0o700))
	testutil.FailErr(t, "symlink link", os.Symlink("real", filepath.Join(rootDir, "link")))

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	if f, err := OpenNoFollowDirectory(osRoot, "real/child"); err != nil {
		t.Fatalf("OpenNoFollowDirectory(real/child) err = %v, want nil", err)
	} else {
		_ = f.Close()
	}

	if _, err := OpenNoFollowDirectory(osRoot, "link"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("OpenNoFollowDirectory(link) err = %v, want os.ErrInvalid", err)
	}
	if _, err := OpenNoFollowDirectory(osRoot, "link/child"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("OpenNoFollowDirectory(link/child) err = %v, want os.ErrInvalid", err)
	}
	if _, err := OpenNoFollowDirectory(osRoot, ".."); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("OpenNoFollowDirectory(..) err = %v, want os.ErrPermission", err)
	}
}

func TestMatchEntryByIdentityPropagatesNonNotExistErrors(t *testing.T) {
	rootDir := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("package a\n"), 0o600))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(rootDir, "b.go"), []byte("package b\n"), 0o600))

	entries, err := os.ReadDir(rootDir)
	testutil.FailErr(t, "ReadDir", err)
	wantInfo, err := os.Lstat(filepath.Join(rootDir, "b.go"))
	testutil.FailErr(t, "Lstat b.go", err)

	// Gone candidate (ErrNotExist) is skipped and subsequent matching candidate is found.
	matched, err := matchEntryByIdentity(entries, ".", wantInfo, func(rel string) (os.FileInfo, error) {
		if rel == "a.go" {
			return nil, os.ErrNotExist
		}
		return os.Lstat(filepath.Join(rootDir, rel))
	})
	testutil.FailErr(t, "match after vanished candidate", err)
	if matched != "b.go" {
		t.Fatalf("matched = %q, want b.go", matched)
	}

	// Non-ErrNotExist error from candidate lstat is returned rather than treated as non-matching.
	_, err = matchEntryByIdentity(entries, ".", wantInfo, func(rel string) (os.FileInfo, error) {
		if rel == "a.go" {
			return nil, os.ErrPermission
		}
		return os.Lstat(filepath.Join(rootDir, rel))
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("match with permission error = %v, want os.ErrPermission", err)
	}
}
