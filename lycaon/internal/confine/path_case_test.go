package confine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// requireFoldingFilesystem skips when the volume under dir is case-sensitive,
// where ~/.ssh and ~/.SSH are different directories.
func requireFoldingFilesystem(t *testing.T, dir string) {
	t.Helper()
	if !FoldsCase(dir) {
		t.Skip("case-sensitive filesystem: a case-variant spelling is a different file here")
	}
}

func TestFoldsCaseMatchesTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "Probe")
	testutil.FailErr(t, "seed probe file", os.WriteFile(name, []byte("x"), 0o600))

	_, statErr := os.Stat(filepath.Join(dir, "probe"))
	// The probe must agree with what the filesystem actually answered.
	if got, want := FoldsCase(dir), statErr == nil; got != want {
		t.Fatalf("FoldsCase = %v, but stat of the flipped spelling succeeded = %v", got, want)
	}
}

func TestPathAtOrUnderFoldsCaseWhereTheFilesystemDoes(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(dir, ".ssh"), 0o700))
	requireFoldingFilesystem(t, dir)

	root := filepath.Join(dir, ".ssh")
	variant := filepath.Join(dir, ".SSH", "id_rsa")
	if !PathAtOrUnder(variant, root) {
		t.Fatalf("PathAtOrUnder(%q, %q) = false, want true", variant, root)
	}
	if !PathEqual(filepath.Join(dir, ".SSH"), root) {
		t.Fatal("PathEqual must fold a case-variant spelling of the same directory")
	}
}

func TestPathAtOrUnderRejectsUnrelatedPaths(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, ".ssh")
	for _, p := range []string{
		filepath.Join(dir, ".sshkeys", "id_rsa"),
		filepath.Join(dir, "ssh"),
		filepath.Join(dir, "other"),
	} {
		if PathAtOrUnder(p, root) {
			t.Errorf("PathAtOrUnder(%q, %q) = true, want false", p, root)
		}
	}
}

// Key-material restrictions apply to case variants of the same path.
func TestKeyMaterialPathFoldsCase(t *testing.T) {
	home := t.TempDir()
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	requireFoldingFilesystem(t, home)
	restore := installKeyMaterialFloor(t, filepath.Join(home, ".ssh"))
	defer restore()

	if !KeyMaterialPath(filepath.Join(home, ".ssh", "id_rsa")) {
		t.Fatal("byte-exact key-material path must match")
	}
	if !KeyMaterialPath(filepath.Join(home, ".SSH", "id_rsa")) {
		t.Fatal("case-variant key-material path must match on a folding filesystem")
	}
}

// ClassifyBlockedWrite drives the approval ladder: an unrecognized path is
// offered as an ordinary directory grant.
func TestClassifyBlockedWriteFoldsCase(t *testing.T) {
	home := t.TempDir()
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	requireFoldingFilesystem(t, home)
	restore := installKeyMaterialFloor(t, filepath.Join(home, ".ssh"))
	defer restore()

	subject := ClassifyBlockedWrite(filepath.Join(home, ".SSH", "id_rsa"))
	if subject.Kind != WriteSubjectKeyMaterial {
		t.Fatalf("kind = %q, want %q — a case-variant spelling must not read as ordinary",
			subject.Kind, WriteSubjectKeyMaterial)
	}
}

// Control-plane restrictions apply to case variants of the config directory.
func TestControlPlaneWriteDeniedFoldsCase(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "PaintedWolf")
	testutil.FailErr(t, "mkdir config dir", os.MkdirAll(configDir, 0o700))
	requireFoldingFilesystem(t, root)
	t.Setenv("LYCAON_CONFIG_DIR", configDir)

	exact := filepath.Join(configDir, "api.token")
	if !ControlPlaneWriteDenied(exact) {
		t.Fatalf("ControlPlaneWriteDenied(%q) = false, want true", exact)
	}
	variant := filepath.Join(root, "paintedwolf", "api.token")
	if !ControlPlaneWriteDenied(variant) {
		t.Fatalf("ControlPlaneWriteDenied(%q) = false — a case-variant spelling reached the control plane", variant)
	}
}

// installKeyMaterialFloor points the pack-derived floor at test roots and
// restores whatever was installed before.
func installKeyMaterialFloor(t *testing.T, roots ...string) func() {
	t.Helper()
	return installKeyMaterial(t, KeyMaterial{Paths: roots})
}

// installKeyMaterial installs floor as the key-material source and restores
// whatever was installed before.
func installKeyMaterial(t *testing.T, floor KeyMaterial) func() {
	t.Helper()
	previous := keyMaterialSource.Load()
	SetKeyMaterialSource(func() KeyMaterial { return floor })
	return func() {
		if previous == nil {
			SetKeyMaterialSource(nil)
			return
		}
		SetKeyMaterialSource(*previous)
	}
}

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
