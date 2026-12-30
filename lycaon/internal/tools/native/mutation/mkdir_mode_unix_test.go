//go:build unix

package mutation

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func directoryMode(t *testing.T, h *harness, name string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(h.path(name))
	testutil.FailErr(t, "stat "+name, err)
	return info.Mode().Perm()
}

// mkdir -m names the mode of the directory it was asked for, exactly. The
// parents it creates on the way, and a directory without -m, are ordinary, and
// a directory that was there keeps its mode.
func TestMkdirGivesItsModeToTheRequestedDirectoryOnly(t *testing.T) {
	for _, umask := range []int{0o022, 0o077} {
		t.Run(fmt.Sprintf("umask %03o", umask), func(t *testing.T) {
			h := newHarness(t, nil)
			listed := listedPermissionModes(t, h)
			before := syscall.Umask(umask)
			t.Cleanup(func() { syscall.Umask(before) })
			mkdir := func(words ...string) {
				t.Helper()
				if res := h.run("", append([]string{"mkdir"}, words...)...); res.err != nil || res.result.Status != 0 {
					t.Fatalf("mkdir %v: %v %q", words, res.err, res.stderr)
				}
			}
			mkdir("-p", "ordinary/below")
			ordinary := directoryMode(t, h, "ordinary")
			if below := directoryMode(t, h, "ordinary/below"); below != ordinary || ordinary != 0o755&^fs.FileMode(umask) {
				t.Fatalf("directories without a named mode have %04o and %04o", ordinary, below)
			}
			for mode := range listed {
				octal := fmt.Sprintf("%03o", mode)
				for parents, target := range []string{octal + "-0", octal + "-1/a", octal + "-2/a/b", octal + "-3/a/b/c"} {
					mkdir("-p", "-m", octal, target)
					if got := directoryMode(t, h, target); got != mode {
						t.Errorf("mkdir -p -m %s %s gave it %04o", octal, target, got)
					}
					for parent := path.Dir(target); parents > 0; parent, parents = path.Dir(parent), parents-1 {
						if got := directoryMode(t, h, parent); got != ordinary {
							t.Errorf("mkdir -p -m %s %s gave the parent %s %04o", octal, target, parent, got)
						}
					}
				}
				mkdir("-p", "-m", octal, "ordinary/below")
				if got := directoryMode(t, h, "ordinary/below"); got != ordinary {
					t.Errorf("mkdir -p -m %s changed an existing directory to %04o", octal, got)
				}
			}
		})
	}
}
