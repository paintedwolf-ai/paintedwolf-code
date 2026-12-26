package wiring

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extstatetest"
)

// installHarnessPacks links (kind: path) each author folder into the harness's
// isolated extension cache, so failures point at the fixture file itself.
func installHarnessPacks(t *testing.T, dirs []string) {
	t.Helper()
	for _, dir := range dirs {
		extstatetest.InstallPack(t, extstatetest.DeviceScope(), "path:"+dir, "", "")
	}
}

// holdReleasedPacks installs each pack's manifest, then adds its units to the
// installed folder.
func holdReleasedPacks(t *testing.T, dirs []string) {
	t.Helper()
	for _, dir := range dirs {
		installed := t.TempDir()
		manifest, err := os.ReadFile(filepath.Join(dir, "extension.yaml"))
		testutil.FailErr(t, "read pack manifest", err)
		testutil.FailErr(t, "write pack manifest", os.WriteFile(filepath.Join(installed, "extension.yaml"), manifest, 0o600))
		extstatetest.InstallPack(t, extstatetest.DeviceScope(), "path:"+installed, "", "")
		testutil.FailErr(t, "remove manifest stand-in", os.Remove(filepath.Join(installed, "extension.yaml")))
		testutil.FailErr(t, "add released units", os.CopyFS(installed, os.DirFS(dir)))
	}
}
