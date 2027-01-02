package confine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// requireFoldingFilesystem skips when the volume under dir is case-sensitive,
// where ~/.ssh and ~/.SSH are different directories.
func requireFoldingFilesystem(t *testing.T, dir string) {
	t.Helper()
	if !fspath.FoldsCase(dir) {
		t.Skip("case-sensitive filesystem: a case-variant spelling is a different file here")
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
