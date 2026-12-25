package processfixture

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// MountDiskImage attaches a private 16 MB volume of the named filesystem at path
// and detaches it by its own device when the test ends.
func MountDiskImage(t *testing.T, path, filesystem string) {
	t.Helper()
	image := filepath.Join(t.TempDir(), "volume.dmg")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", "create", "-quiet", "-size", "16m", "-fs", filesystem, "-volname", "PWTEST", image).CombinedOutput(); err != nil {
		t.Fatalf("create image: %v: %s", err, out)
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", "attach", "-nobrowse", "-noverify", "-mountpoint", path, image).CombinedOutput()
	if err != nil {
		t.Fatalf("attach image: %v: %s", err, out)
	}
	device := regexp.MustCompile(`/dev/disk[0-9]+`).Find(bytes.TrimSpace(out))
	if device == nil {
		t.Fatalf("attach reported no device: %s", out)
	}
	t.Cleanup(func() {
		detach, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if out, err := exec.CommandContext(detach, "/usr/bin/hdiutil", "detach", "-force", string(device)).CombinedOutput(); err != nil {
			t.Errorf("detach %s: %v: %s", device, err, out)
		}
	})
}
