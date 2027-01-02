package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNearestExistingDirBoundary(t *testing.T) {
	if got := nearestExistingDir(""); got != "" {
		t.Fatalf("nearestExistingDir(\"\") = %q, want empty", got)
	}
	if got := nearestExistingDir("   "); got != "" {
		t.Fatalf("nearestExistingDir(spaces) = %q, want empty", got)
	}
	dir := t.TempDir()
	regFile := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(regFile, []byte("data"), 0o644))

	// Deep non-existent path under a regular file resolves back to existing parent dir, never the file.
	if got := nearestExistingDir(filepath.Join(regFile, "a", "b")); got != dir {
		t.Fatalf("nearestExistingDir(under file) = %q, want %q", got, dir)
	}
	if got := nearestExistingDir(filepath.Join(dir, "missing", "nested")); got != dir {
		t.Fatalf("nearestExistingDir(missing nested) = %q, want %q", got, dir)
	}
}

func TestVolumeFoldsCaseBoundaries(t *testing.T) {
	// Establish the parent filesystem decision on an alphabetic entry.
	alphaDir := t.TempDir()
	testutil.FailErr(t, "write alpha entry", os.WriteFile(filepath.Join(alphaDir, "alpha"), []byte("x"), 0o644))
	_, statErr := os.Stat(filepath.Join(alphaDir, "ALPHA"))
	wantFolds := statErr == nil
	if got := volumeFoldsCase(alphaDir); got != wantFolds {
		t.Fatalf("volumeFoldsCase(alphaDir) = %v, want %v", got, wantFolds)
	}

	// Absent path walks up via nearestExistingDir (FoldsCase) to the decided parent filesystem
	// consistently across Darwin Statfs and non-Darwin probeFold.
	absent := filepath.Join(alphaDir, "absent")
	if got := FoldsCase(absent); got != wantFolds {
		t.Fatalf("FoldsCase(absent) = %v, want %v", got, wantFolds)
	}

	digits := filepath.Join(alphaDir, "digits")
	testutil.FailErr(t, "mkdir digits", os.MkdirAll(digits, 0o755))
	testutil.FailErr(t, "write numeric entry", os.WriteFile(filepath.Join(digits, "12345"), []byte("x"), 0o644))
	if got := volumeFoldsCase(digits); got != wantFolds {
		t.Fatalf("volumeFoldsCase(digits) = %v, want %v", got, wantFolds)
	}

	// Dangling symlink is handled via Lstat without following target.
	symDir := filepath.Join(alphaDir, "sym")
	testutil.FailErr(t, "mkdir symDir", os.MkdirAll(symDir, 0o755))
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(symDir, "betaLink")); err != nil {
		// ERROR_PRIVILEGE_NOT_HELD (1314) is the specific Windows missing-symlink-privilege errno.
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Logf("skipping symlink probe on windows without symlink privilege: %v", err)
			return
		}
		testutil.FailErr(t, "create dangling symlink", err)
	}
	if got := volumeFoldsCase(symDir); got != wantFolds {
		t.Fatalf("volumeFoldsCase(symDir) = %v, want %v", got, wantFolds)
	}
}
