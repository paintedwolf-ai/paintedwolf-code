//go:build linux

package launchguard

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNixGenerationNamesExactStoreSelections(t *testing.T) {
	store := "/nix/store"
	output := store + "/0123456789abcdfghijklmnpqrsvwxyz-demo"
	generation := output + "/lib/painted-wolf-code"
	policy := GenerationPolicy{GenerationRoot: generation, LogicalInstallRoot: generation, LibraryRoots: []string{output + "/lib"}}
	if err := policy.validateNixSelection(); err != nil {
		testutil.FailErr(t, "policy.validateNixSelection failed", err)
	}
	if _, err := policy.openSelected(output+"/bin/unselected", false); err == nil {
		t.Fatal("unexpected unselected executable")
	}
	for _, bad := range []string{store, output, output + "/../other/lib", filepath.Dir(store), store + "/unhashed/lib"} {
		invalid := policy
		invalid.LibraryRoots = []string{bad}
		if err := invalid.validateNixSelection(); err == nil {
			t.Errorf("accepted invalid library selection %q", bad)
		}
	}
}
