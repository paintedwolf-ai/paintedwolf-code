package configdir_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/testutil"
)

// devChannelDirName is the directory name with the development channel
// requested: a release build has no such channel.
func devChannelDirName() string {
	if configdir.IsDevelopmentBuild() {
		return configdir.DirNameDev
	}
	return configdir.DirNameProd
}

// overriddenRoot is the root with an override set. A release build ignores it,
// except the performance build.
func overriddenRoot(home, override string) string {
	if configdir.IsDevelopmentBuild() || configdir.IsPerformanceBuild() {
		return override
	}
	return filepath.Join(home, ".config", configdir.DirNameProd)
}

func TestChannelDirNameProdByDefault(t *testing.T) {
	testutil.IsolateHome(t)
	if got := configdir.ChannelDirName(); got != configdir.DirNameProd {
		t.Fatalf("ChannelDirName() = %q want %q", got, configdir.DirNameProd)
	}
	if got, want := configdir.Label(), "~/.config/"+configdir.DirNameProd; got != want {
		t.Fatalf("Label() = %q want %q", got, want)
	}
}

func TestChannelDirNameDev(t *testing.T) {
	testutil.IsolateHome(t)
	t.Setenv(configdir.EnvDev, "1")
	want := devChannelDirName()
	if got := configdir.ChannelDirName(); got != want {
		t.Fatalf("ChannelDirName() = %q want %q", got, want)
	}
	if got := configdir.Label(); got != "~/.config/"+want {
		t.Fatalf("Label() = %q", got)
	}
}

func TestHarnessChannelRequiresDevelopmentAndExplicitHarness(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	if got, want := configdir.IsHarnessChannel(), configdir.IsDevelopmentBuild(); got != want {
		t.Fatalf("IsHarnessChannel() with both flags = %v, want %v on this build", got, want)
	}
	t.Setenv(configdir.EnvHarness, "")
	if configdir.IsHarnessChannel() {
		t.Fatal("development channel enabled harness controls without the harness flag")
	}
}

func TestUserConfigDirOverride(t *testing.T) {
	home, override := testutil.IsolateHome(t), t.TempDir()
	t.Setenv(configdir.EnvConfigDir, override)
	got, err := configdir.UserConfigDir()
	testutil.FailErr(t, "UserConfigDir", err)
	if want := overriddenRoot(home, override); got != want {
		t.Fatalf("UserConfigDir() = %q want %q", got, want)
	}
	// Channel label is independent of the override path.
	t.Setenv(configdir.EnvDev, "1")
	if got := configdir.Label(); got != "~/.config/"+devChannelDirName() {
		t.Fatalf("Label() with override = %q", got)
	}
}

func TestRootDoesNotCreateOrRestrictStorage(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "existing"}[exists], func(t *testing.T) {
			home, override := testutil.IsolateHome(t), filepath.Join(t.TempDir(), "state")
			t.Setenv(configdir.EnvConfigDir, override)
			root := overriddenRoot(home, override)
			if exists {
				testutil.FailErr(t, "create root", os.MkdirAll(root, 0o755))
				testutil.FailErr(t, "set root mode", os.Chmod(root, 0o755))
			}
			got, err := configdir.Root()
			testutil.FailErr(t, "Root", err)
			if got != root {
				t.Fatalf("Root() = %q, want %q", got, root)
			}
			info, err := os.Stat(root)
			if !exists {
				if !os.IsNotExist(err) {
					t.Fatalf("root lookup changed missing storage: info=%v err=%v", info, err)
				}
			} else {
				testutil.FailErr(t, "stat root", err)
				if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
					t.Fatalf("root lookup changed mode to %o", info.Mode().Perm())
				}
			}
			created, err := configdir.UserConfigDir()
			testutil.FailErr(t, "UserConfigDir", err)
			if created != got {
				t.Fatalf("lookup %q and storage %q disagree", got, created)
			}
			assertOwnerOnly(t, created)
		})
	}
}

// Host storage resolves under ~/.config/<channel> on every channel: never a
// dotted directory in home, and never XDG_CONFIG_HOME.
func TestRootTracksSelectedChannelAndHome(t *testing.T) {
	for _, dev := range []string{"", "1"} {
		home := testutil.IsolateHome(t)
		t.Setenv(configdir.EnvDev, dev)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		want := filepath.Join(home, ".config", configdir.ChannelDirName())
		root, err := configdir.Root()
		testutil.FailErr(t, "Root", err)
		if root != want {
			t.Fatalf("Root() = %q, want %q", root, want)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("lookup changed home-derived storage: %v", err)
		}
		created, err := configdir.UserConfigDir()
		testutil.FailErr(t, "UserConfigDir", err)
		if created != want {
			t.Fatalf("UserConfigDir() = %q, want %q", created, want)
		}
		entries, err := os.ReadDir(home)
		testutil.FailErr(t, "list home", err)
		if len(entries) != 1 || entries[0].Name() != ".config" {
			t.Fatalf("home holds %v, want only .config", entries)
		}
	}
}

func TestUserConfigDirUsesSelectedHome(t *testing.T) {
	home := testutil.IsolateHome(t)
	got, err := configdir.UserConfigDir()
	testutil.FailErr(t, "UserConfigDir", err)
	want := filepath.Join(home, ".config", configdir.DirNameProd)
	if got != want {
		t.Fatalf("UserConfigDir() = %q, want %q", got, want)
	}
	info, err := os.Stat(got)
	testutil.FailErr(t, "stat config dir", err)
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", got)
	}
	assertOwnerOnly(t, got)
}

func TestUserConfigDirTightensAnExistingOverrideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not the access control on Windows")
	}
	home, override := testutil.IsolateHome(t), t.TempDir()
	t.Setenv(configdir.EnvConfigDir, override)
	root := overriddenRoot(home, override)
	testutil.FailErr(t, "create root", os.MkdirAll(root, 0o755))
	testutil.FailErr(t, "loosen root", os.Chmod(root, 0o755))

	got, err := configdir.UserConfigDir()
	testutil.FailErr(t, "UserConfigDir", err)
	if got != root {
		t.Fatalf("UserConfigDir() = %q want %q", got, root)
	}
	assertOwnerOnly(t, got)
}

func assertOwnerOnly(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(dir)
	testutil.FailErr(t, "stat config dir", err)
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir %q has mode %o want 700", dir, perm)
	}
}
