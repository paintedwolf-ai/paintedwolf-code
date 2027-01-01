package testvolume

import (
	"bytes"
	"path/filepath"
	"regexp"
	"testing"
)

// MountDiskImage attaches a private 16 MB volume of the named filesystem at path
// and detaches it by its own device when the test ends.
func MountDiskImage(t *testing.T, path, filesystem string) {
	t.Helper()
	image := filepath.Join(t.TempDir(), "volume.dmg")
	if out, err := runHdiutil("create", "-quiet", "-size", "16m", "-fs", filesystem, "-volname", "PWTEST", image); err != nil {
		t.Fatalf("create image: %v: %s", err, out)
	}
	out, err := runHdiutil("attach", "-nobrowse", "-noverify", "-mountpoint", path, image)
	if err != nil {
		t.Fatalf("attach image: %v: %s", err, out)
	}
	device := regexp.MustCompile(`/dev/disk[0-9]+`).Find(bytes.TrimSpace(out))
	if device == nil {
		t.Fatalf("attach reported no device: %s", out)
	}
	t.Cleanup(func() {
		if out, err := runHdiutil("detach", "-force", string(device)); err != nil {
			t.Errorf("detach %s: %v: %s", device, err, out)
		}
	})
}
