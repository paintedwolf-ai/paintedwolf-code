//go:build linux

package linuxsandbox

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadRulesHoldADeniedPathByItsWay(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{".bashrc", "projects", ".config"} {
		testutil.FailErr(t, "fixture "+name, os.Mkdir(filepath.Join(home, name), 0o700))
	}
	testutil.FailErr(t, "fixture link", os.Symlink("projects", filepath.Join(home, "link")))
	absent, present := filepath.Join(home, ".config", "gcloud"), filepath.Join(home, ".config", "present")
	testutil.FailErr(t, "fixture present", os.Mkdir(present, 0o700))
	rules, err := readRules(Filesystem{Hidden: []string{absent, present}})
	testutil.FailErr(t, "read rules", err)
	byPath := map[string]uint64{}
	for _, r := range rules {
		if (r.path == absent || r.path == present) != r.mountedOnly {
			t.Errorf("%s is granted without its placeholder: %v", r.path, !r.mountedOnly)
		}
		byPath[r.path] = r.access
	}
	for _, dir := range []string{"/", home, filepath.Join(home, ".config")} {
		if byPath[dir] != unix.LANDLOCK_ACCESS_FS_READ_DIR {
			t.Fatalf("%s on the way grants %#x, want listing only", dir, byPath[dir])
		}
	}
	for _, beside := range []string{filepath.Join(home, ".bashrc"), filepath.Join(home, "projects"), "/usr"} {
		if byPath[beside] != landlockReadExecute {
			t.Fatalf("%s beside the way grants %#x, want read and execute", beside, byPath[beside])
		}
	}
	if _, ok := byPath[filepath.Join(home, "link")]; ok {
		t.Fatal("a symlink was ruled; its target is ruled where it lives")
	}
}

func TestReadRulesLeaveADeniedPathInsideAWriteRootToItsGrant(t *testing.T) {
	root := t.TempDir()
	rules, err := readRules(Filesystem{Hidden: []string{filepath.Join(root, "absent")}, WriteRoots: []string{root}})
	testutil.FailErr(t, "read rules", err)
	if len(rules) != 1 || rules[0].path != "/" {
		t.Fatalf("rules = %+v, want only /", rules)
	}
}

func TestReadRulesPassAFolderThatCannotBeListed(t *testing.T) {
	above := filepath.Join(t.TempDir(), "above")
	home := filepath.Join(above, "home")
	testutil.FailErr(t, "fixture", os.MkdirAll(filepath.Join(home, "projects"), 0o700))
	testutil.FailErr(t, "close the folder", os.Chmod(above, 0o100))
	t.Cleanup(func() { _ = os.Chmod(above, 0o700) })
	rules, err := readRules(Filesystem{Hidden: []string{filepath.Join(home, "keys")}})
	testutil.FailErr(t, "read rules", err)
	for _, r := range rules {
		if r.path == filepath.Join(home, "projects") {
			return
		}
	}
	t.Fatal("the folder beside the denied path was not granted")
}

func TestLandlockProbeRefusedSeparatesCreationFromCleanup(t *testing.T) {
	dir := t.TempDir()
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open probe dir", err)
	probe := landlockProbe{fd: dirFD}
	t.Cleanup(probe.close)

	origOpenat, origUnlinkat := probeOpenat, probeUnlinkat
	t.Cleanup(func() {
		probeOpenat, probeUnlinkat = origOpenat, origUnlinkat
	})

	// Creation succeeds on the real directory fd, while unlink cleanup fails with EACCES:
	// refused() MUST return false (cleanup EACCES must never attest Landlock restriction).
	probeOpenat = origOpenat
	probeUnlinkat = func(dirfd int, path string, flags int) error {
		_ = origUnlinkat(dirfd, path, flags)
		return unix.EACCES
	}
	if probe.refused() {
		t.Fatal("probe.refused() = true when Openat succeeded and only Unlinkat cleanup returned EACCES")
	}

	// Non-EACCES Openat failure must not attest restriction.
	probeOpenat = func(int, string, int, uint32) (int, error) {
		return -1, unix.ENOSPC
	}
	probeUnlinkat = origUnlinkat
	if probe.refused() {
		t.Fatal("probe.refused() = true when Openat failed with ENOSPC")
	}

	// Only EACCES on Openat itself attests Landlock creation denial.
	probeOpenat = func(int, string, int, uint32) (int, error) {
		return -1, unix.EACCES
	}
	if !probe.refused() {
		t.Fatal("probe.refused() = false when Openat failed with EACCES")
	}
}
