//go:build linux

package launchguard

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDesktopEnvironmentKeepsOnlySessionFacts(t *testing.T) {
	home := t.TempDir()
	got := DesktopEnvironment([]string{
		"HOME=" + home, "PATH=/usr/bin", "WAYLAND_DISPLAY=wayland-0", "LC_TIME=C", "LANG=C.UTF-8",
		"PATH=/attacker/bin", "LD_PRELOAD=/tmp/x.so", "GTK_MODULES=x", "GTK_PATH=/tmp", "GIO_EXTRA_MODULES=/tmp",
		"GDK_PIXBUF_MODULE_FILE=/tmp/x", "LYCAON_SANDBOX=off", "LYCAON_BYPASS_APPROVALS=1", "SSL_CERT_FILE=/tmp/ca",
		"PW_PROTECTED_LAUNCH=1", "PW_PROTECTED_LAUNCH=forged", "WEBKIT_INJECTED_BUNDLE_PATH=/tmp", "PYTHONPATH=/tmp", "malformed", "=empty", "DISPLAY=:0\x00x",
	}, uint32(os.Getuid()))
	want := []string{"HOME=" + home, "PATH=/usr/bin", "WAYLAND_DISPLAY=wayland-0", "LC_TIME=C", "LANG=C.UTF-8"}
	if !slices.Equal(got, want) {
		t.Fatalf("desktop environment = %q, want %q", got, want)
	}
}

func TestDesktopEnvironmentRequiresAnOwnedHome(t *testing.T) {
	for _, home := range []string{"relative/home", "/proc/1", "/nonexistent-home-for-test", "/"} {
		if got := DesktopEnvironment([]string{"HOME=" + home}, uint32(os.Getuid())); len(got) != 0 {
			t.Fatalf("HOME %q crossed: %q", home, got)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	testutil.FailErr(t, "write file", os.WriteFile(file, nil, 0o600))
	if got := DesktopEnvironment([]string{"HOME=" + file}, uint32(os.Getuid())); len(got) != 0 {
		t.Fatalf("a regular file crossed as HOME: %q", got)
	}
	link := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "symlink home", os.Symlink(t.TempDir(), link))
	if got := DesktopEnvironment([]string{"HOME=" + link}, uint32(os.Getuid())); len(got) != 0 {
		t.Fatalf("a symlink crossed as HOME: %q", got)
	}
}

func TestScrubBootstrapEnvironmentClearsProcessEnvironment(t *testing.T) {
	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, entry := range saved {
			if k, v, ok := cutEnv(entry); ok {
				_ = os.Setenv(k, v) //nolint:usetesting // Restore the complete environment after the scrubber cleared it.
			}
		}
		scrubbedSession = nil
		scrubbedOnce = false
	})

	os.Clearenv()
	t.Setenv("HOME", "/nonexistent-caller-home")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("GODEBUG", "inittrace=1")
	t.Setenv("GOTRACEBACK", "crash")
	t.Setenv("GOCOVERDIR", "/tmp")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	scrubbedSession = nil
	scrubbedOnce = false

	got := ScrubBootstrapEnvironment()
	if len(os.Environ()) != 0 {
		t.Fatalf("process environment not cleared: %v", os.Environ())
	}
	want := []string{"HOME=/nonexistent-caller-home", "PATH=/usr/bin:/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("ScrubBootstrapEnvironment() = %q, want %q", got, want)
	}
	if !slices.Equal(ScrubBootstrapEnvironment(), want) {
		t.Fatal("ScrubBootstrapEnvironment was not idempotent")
	}
	if os.Getuid() > 0 && !DropPrivilegesForError() {
		t.Fatal("DropPrivilegesForError failed for unprivileged test user")
	}
}

func cutEnv(entry string) (string, string, bool) {
	for i := 0; i < len(entry); i++ {
		if entry[i] == '=' {
			return entry[:i], entry[i+1:], true
		}
	}
	return "", "", false
}

func TestPrependDesktopBwrapGuard(t *testing.T) {
	root := t.TempDir()
	base := []string{"HOME=/home/test", "PATH=/usr/bin:/bin"}
	if got := prependDesktopBwrapGuard(base, root); !slices.Equal(got, base) {
		t.Fatalf("without bwrap link = %q, want %q", got, base)
	}
	dir := filepath.Join(root, glycinBwrapRelativeDir)
	testutil.FailErr(t, "mkdir glycin dir", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "symlink bwrap", os.Symlink("../../bin/pw-launch-entry", filepath.Join(dir, "bwrap")))

	got := prependDesktopBwrapGuard(base, root)
	want := []string{"HOME=/home/test", "PATH=" + dir + ":/usr/bin:/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("existing PATH = %q, want %q", got, want)
	}
	if got := prependDesktopBwrapGuard([]string{"PATH="}, root); !slices.Equal(got, []string{"PATH=" + dir}) {
		t.Fatalf("empty PATH = %q", got)
	}
	if got := prependDesktopBwrapGuard([]string{"HOME=/home/test"}, root); !slices.Equal(got, []string{"HOME=/home/test", "PATH=" + dir + ":/usr/bin:/bin"}) {
		t.Fatalf("absent PATH = %q", got)
	}
}
