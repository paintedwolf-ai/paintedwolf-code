package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestWriteRootRefusalHoldsForEverySpelling checks aliases of protected roots.
func TestWriteRootRefusalHoldsForEverySpelling(t *testing.T) {
	km, err := detectionpack.BundledKeyMaterialPaths()
	testutil.FailErr(t, "bundled key material", err)
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: km} })
	// Later tests in this binary rely on the floor TestMain installs.
	t.Cleanup(func() { confine.SetKeyMaterialSource(testKeyMaterial) })

	cs, err := detectionpack.BundledCredentialStorePaths()
	testutil.FailErr(t, "bundled credential stores", err)
	confine.SetCredentialStorePathsSource(func() []string { return cs })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	for _, dir := range []string{configDir, filepath.Join(home, ".ssh"), filepath.Join(home, ".gnupg")} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	resolvedConfigDir, err := configdir.UserConfigDir()
	testutil.FailErr(t, "user config dir", err)

	targets := []string{resolvedConfigDir, filepath.Join(home, ".ssh"), filepath.Join(home, ".gnupg")}
	checked := 0
	for _, target := range targets {
		if confine.ValidateGrantedWriteRoots([]string{target}) == nil {
			t.Errorf("protected target %q was not refused directly", target)
			continue
		}
		for name, alias := range testutil.AliasSpellings(t, target) {
			checked++
			if confine.ValidateGrantedWriteRoots([]string{alias}) == nil {
				t.Errorf("%s via %s: %q is refused but the same directory spelled %q is accepted",
					target, name, target, alias)
			}
		}
	}
	if checked == 0 {
		t.Fatal("checked 0 alias spellings of refused write roots")
	}
}
