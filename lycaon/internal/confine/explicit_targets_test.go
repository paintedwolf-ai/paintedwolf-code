package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIsStrictUserDataDescendantAndProtections(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "custom-xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	configDir := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)

	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath catalog", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	prevKeys := confine.SetKeyMaterialPathsSource(func() []string {
		return []string{"~/.ssh/", "~/.local/share/keyrings/"}
	})
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(prevKeys) })

	shareDir := filepath.Join(home, ".local", "share")
	for _, dir := range []string{
		filepath.Join(shareDir, "my-project", "keyrings"),
		filepath.Join(shareDir, "my-project", "pki"),
		filepath.Join(shareDir, "my-project", "cache"),
		filepath.Join(shareDir, "paintedwolf-user-notes"),
		filepath.Join(shareDir, "keyrings"),
		filepath.Join(shareDir, "pki"),
		filepath.Join(shareDir, "pnpm", "store"),
		filepath.Join(xdgData, "my-app"),
		filepath.Join(xdgData, "NuGet", "http-cache"),
		filepath.Join(home, ".ssh"),
		configDir,
	} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	// Symlink escape from user-data subfolder into protected key material.
	escapeLink := filepath.Join(shareDir, "my-project", "escape-keys")
	testutil.FailErr(t, "symlink escape", os.Symlink(filepath.Join(shareDir, "keyrings"), escapeLink))

	// Eligible strict descendants.
	for _, allowed := range []string{
		filepath.Join(shareDir, "my-project"),
		filepath.Join(shareDir, "my-project", "app.log"),
		filepath.Join(shareDir, "my-project", "keyrings", "note.txt"),
		filepath.Join(shareDir, "my-project", "pki", "note.txt"),
		filepath.Join(shareDir, "my-project", "cache", "note.txt"),
		filepath.Join(shareDir, "paintedwolf-user-notes"),
		filepath.Join(shareDir, "paintedwolf-user-notes", "todo.md"),
		filepath.Join(xdgData, "my-app"),
		filepath.Join(xdgData, "my-app", "data.json"),
	} {
		if !confine.IsStrictUserDataDescendant(allowed) {
			t.Errorf("IsStrictUserDataDescendant(%q) = false, want true", allowed)
		}
	}

	// Broad roots, protected paths, package stores, control plane, and symlink escapes must be rejected.
	for _, denied := range []string{
		home,
		shareDir,
		xdgData,
		filepath.Join(shareDir, "keyrings"),
		filepath.Join(shareDir, "keyrings", "login.keyring"),
		filepath.Join(shareDir, "pki"),
		filepath.Join(shareDir, "pki", "nssdb", "cert9.db"),
		filepath.Join(shareDir, "pnpm", "store"),
		filepath.Join(shareDir, "pnpm", "store", "v3", "pkg"),
		filepath.Join(xdgData, "NuGet", "http-cache", "pkg"),
		filepath.Join(home, ".cache", "foo"),
		filepath.Join(home, ".local", "state", "foo"),
		filepath.Join(home, ".ssh", "id_rsa"),
		configDir,
		filepath.Join(configDir, "db.sqlite"),
		escapeLink,
		filepath.Join(escapeLink, "secret"),
	} {
		if confine.IsStrictUserDataDescendant(denied) {
			t.Errorf("IsStrictUserDataDescendant(%q) = true, want false", denied)
		}
	}
}

func TestIsStrictUserDataDescendantFailsClosedWithoutPolicy(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	prev := confine.SetProtectedObservationPathsSource(nil)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	target := filepath.Join(home, ".local", "share", "my-project")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
	if confine.IsStrictUserDataDescendant(target) {
		t.Fatal("IsStrictUserDataDescendant must fail closed when protected policy source is unavailable")
	}
}

func TestXDGDataHomeCollisionWithProtectedRootRejected(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cacheDir := filepath.Join(home, ".cache")
	testutil.FailErr(t, "mkdir cache", os.MkdirAll(filepath.Join(cacheDir, "app"), 0o700))

	t.Setenv("XDG_DATA_HOME", cacheDir)
	if confine.IsStrictUserDataDescendant(filepath.Join(cacheDir, "app")) {
		t.Fatal("XDG_DATA_HOME colliding with ~/.cache must not be eligible")
	}

	wholeTemp := fspath.CanonicalPath(t.TempDir())
	t.Setenv("TMPDIR", wholeTemp)
	t.Setenv("XDG_DATA_HOME", wholeTemp)
	if confine.IsStrictUserDataDescendant(filepath.Join(wholeTemp, "app")) {
		t.Fatal("XDG_DATA_HOME colliding with shared temp root must not be eligible")
	}
}
