//go:build linux

package launchguard

import (
	"os"
	"path/filepath"
	"syscall"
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

type nixTestFileInfo struct {
	os.FileInfo
	mode os.FileMode
	uid  uint32
}

func (f nixTestFileInfo) Mode() os.FileMode { return f.mode }
func (f nixTestFileInfo) IsDir() bool       { return f.mode.IsDir() }
func (f nixTestFileInfo) Sys() any          { return &syscall.Stat_t{Uid: f.uid} }

func TestNixStoreDirectoryOwnershipAndImmutableCode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		info    nixTestFileInfo
		storeOK bool
		codeOK  bool
	}{
		{"read-only root directory", nixTestFileInfo{mode: os.ModeDir | 0o555, uid: trustedOwner}, true, true},
		{"Nix group-write convention", nixTestFileInfo{mode: os.ModeDir | os.ModeSticky | 0o775, uid: trustedOwner}, true, false},
		{"group-writable without sticky bit", nixTestFileInfo{mode: os.ModeDir | 0o775, uid: trustedOwner}, false, false},
		{"different owner", nixTestFileInfo{mode: os.ModeDir | 0o555, uid: trustedOwner + 1}, false, false},
		{"owner-writable code", nixTestFileInfo{mode: 0o755, uid: trustedOwner}, false, false},
		{"immutable executable", nixTestFileInfo{mode: 0o555, uid: trustedOwner}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := trustedNixStore(tc.info); (err == nil) != tc.storeOK {
				t.Errorf("store trust = %v, want allowed=%t", err, tc.storeOK)
			}
			if err := immutableNixObject(tc.info); (err == nil) != tc.codeOK {
				t.Errorf("code trust = %v, want allowed=%t", err, tc.codeOK)
			}
		})
	}
}
