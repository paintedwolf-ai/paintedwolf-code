package detectionpack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveEffectReachConfinesCargoAndNpmConfigReads(t *testing.T) {
	projectDir := t.TempDir()
	outsideDir := t.TempDir()

	// Seed an outside cargo config and outside .npmrc that claim localhost registries.
	outsideCargo := filepath.Join(outsideDir, ".cargo")
	testutil.FailErr(t, "mkdir outside .cargo", os.MkdirAll(outsideCargo, 0o755))
	testutil.FailErr(t, "write outside cargo config", os.WriteFile(
		filepath.Join(outsideCargo, "config.toml"),
		[]byte("[registries]\nlocal-reg = { index = \"http://127.0.0.1:8081/git\" }\n"),
		0o600,
	))
	testutil.FailErr(t, "write outside cargo home config", os.WriteFile(
		filepath.Join(outsideDir, "config.toml"),
		[]byte("[registries]\nlocal-reg = { index = \"http://127.0.0.1:8081/git\" }\n"),
		0o600,
	))
	testutil.FailErr(t, "write outside npmrc", os.WriteFile(
		filepath.Join(outsideDir, ".npmrc"),
		[]byte("registry=http://127.0.0.1:4873\n"),
		0o600,
	))

	// Outside cwd and outside CARGO_HOME must not be read.
	if got := ResolveEffectReach("command", map[string]any{
		"command": "cargo publish --registry local-reg",
		"cwd":     outsideDir,
		"env":     map[string]any{"CARGO_HOME": outsideDir},
	}, projectDir, []string{projectDir}); got != EffectReachUnproven {
		t.Fatalf("cargo outside cwd/CARGO_HOME reach = %q, want %q", got, EffectReachUnproven)
	}
	if got := ResolveEffectReach("command", map[string]any{
		"command": "npm publish",
		"cwd":     outsideDir,
	}, projectDir, []string{projectDir}); got != EffectReachUnproven {
		t.Fatalf("npm outside cwd reach = %q, want %q", got, EffectReachUnproven)
	}

	// Symlink inside project pointing to outside .npmrc must not be followed.
	testutil.FailErr(t, "symlink npmrc", os.Symlink(filepath.Join(outsideDir, ".npmrc"), filepath.Join(projectDir, ".npmrc")))
	if got := ResolveEffectReach("command", map[string]any{
		"command": "npm publish",
	}, projectDir, []string{projectDir}); got != EffectReachRemote {
		t.Fatalf("npm symlinked .npmrc reach = %q, want %q", got, EffectReachRemote)
	}

	// Oversized config file is refused by the byte bound.
	prevMax := maxRegistryConfigBytes
	t.Cleanup(func() { maxRegistryConfigBytes = prevMax })
	maxRegistryConfigBytes = 32
	inProj := t.TempDir()
	testutil.FailErr(t, "write oversized npmrc", os.WriteFile(
		filepath.Join(inProj, ".npmrc"),
		[]byte("# "+strings.Repeat("x", 64)+"\nregistry=http://127.0.0.1:4873\n"),
		0o600,
	))
	if got := ResolveEffectReach("command", map[string]any{
		"command": "npm publish",
	}, inProj, []string{inProj}); got != EffectReachRemote {
		t.Fatalf("npm oversized .npmrc reach = %q, want %q", got, EffectReachRemote)
	}
}
