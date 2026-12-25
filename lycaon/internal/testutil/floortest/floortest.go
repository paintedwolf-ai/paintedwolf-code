// Package floortest points the confine write floors at the bundled packs.
package floortest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/testutil"
)

// UseBundled installs the bundled key-material and credential-store floor
// paths for one test and restores the previous sources afterwards.
func UseBundled(t testing.TB) {
	t.Helper()
	keys, err := detectionpack.BundledKeyMaterialPaths()
	testutil.FailErr(t, "load key-material pack", err)
	stores, err := detectionpack.BundledCredentialStorePaths()
	testutil.FailErr(t, "load credential-store pack", err)
	prevKeys := confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: keys} })
	prevStores := confine.SetCredentialStorePathsSource(func() []string { return stores })
	t.Cleanup(func() {
		confine.SetKeyMaterialSource(prevKeys)
		confine.SetCredentialStorePathsSource(prevStores)
	})
}
