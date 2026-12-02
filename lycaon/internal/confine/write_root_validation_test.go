package confine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestValidateAttachedWriteRootsAcceptsStateAncestorsWithoutMutation(t *testing.T) {
	safe := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(safe, "state"))
	roots := []string{safe, string(filepath.Separator)}
	if err := ValidateAttachedWriteRoots(roots); err != nil {
		t.Fatalf("state ancestor root was refused: %v", err)
	}
	if roots[0] != safe || roots[1] != string(filepath.Separator) {
		t.Fatalf("ValidateAttachedWriteRoots mutated roots: %v", roots)
	}
}

func TestValidateAttachedWriteRootsKeepsDirectStateEditorOnly(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "fixture-state")
	inside := filepath.Join(state, "private")
	testutil.FailErr(t, "create synthetic state", os.MkdirAll(inside, 0o700))
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "off")
	link := filepath.Join(t.TempDir(), "root")
	testutil.FailErr(t, "create state directory alias", os.Symlink(inside, link))

	for _, path := range []string{state, inside, link} {
		if err := ValidateAttachedWriteRoots([]string{path}); err == nil || err.Code != WriteRootCodeSecretStore {
			t.Fatalf("direct state root %q was admitted: %v", path, err)
		}
	}
}

func TestValidateAttachedWriteRootsAllowsSafeRoot(t *testing.T) {
	root := t.TempDir()
	if err := ValidateAttachedWriteRoots([]string{root}); err != nil {
		t.Fatalf("validate safe root %q: %v; read-deny=%v write-deny=%v", root, err, SecretReadDenyRoots(), KeyMaterialWritePaths())
	}
}

// Reviewed ancestors retain the exact-path floors for state and credentials.
func TestValidateGrantedWriteRootsLane(t *testing.T) {
	SetCredentialStorePathsSource(func() []string { return credentialStorePathFixture })
	t.Cleanup(func() { SetCredentialStorePathsSource(nil) })
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "resolve home", err)

	dockerParent := filepath.Join(home, ".docker")
	if err := ValidateGrantedWriteRoots([]string{dockerParent}); err != nil {
		t.Fatalf("granted store ancestor refused: %v", err)
	}
	if err := ValidateAttachedWriteRoots([]string{dockerParent}); err != nil {
		t.Fatalf("attached store ancestor refused: %v", err)
	}
	state := filepath.Join(home, ".config", "fixture-state")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	if err := ValidateGrantedWriteRoots([]string{home}); err != nil {
		t.Fatalf("reviewed state ancestor refused: %v", err)
	}
	if err := ValidateGrantedWriteRoots([]string{state}); err == nil || err.Code != WriteRootCodeControlPlane {
		t.Fatalf("state directory should require an exact file: %v", err)
	}

	link := filepath.Join(t.TempDir(), "store")
	testutil.FailErr(t, "create symlink", os.Symlink(filepath.Join(home, ".kube"), link))
	if err := ValidateGrantedWriteRoots([]string{link}); !errors.Is(err, ErrWriteRootRefused) {
		t.Fatalf("symlink alias of a store accepted on the granted lane: %v", err)
	}
}

func TestValidateEffectiveWriteRootsRefusesStateAncestors(t *testing.T) {
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "resolve home", err)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	for _, root := range []string{home, string(filepath.Separator)} {
		if err := validateEffectiveWriteRoots([]string{root}, nil); err == nil || err.Code != WriteRootCodeContainsState {
			t.Fatalf("state ancestor %s admitted: %v", root, err)
		}
	}
	if err := validateEffectiveWriteRoots([]string{"relative"}, nil); err == nil {
		t.Fatal("relative root accepted")
	}
}

func TestReadOnlyScratchIdentityAfterAliasResolution(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	own := enginepaths.SessionScratchUnder(state, "current")
	sibling := enginepaths.SessionScratchUnder(state, "other")
	testutil.FailErr(t, "create sibling", os.MkdirAll(sibling, 0700))
	testutil.FailErr(t, "link assigned folder", os.Symlink(sibling, own))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("session folder alias accepted")
	}
	testutil.FailErr(t, "remove folder alias", os.Remove(own))
	testutil.FailErr(t, "remove sibling", os.Remove(sibling))
	parent := filepath.Dir(own)
	testutil.FailErr(t, "remove scratch parent", os.Remove(parent))
	testutil.FailErr(t, "link scratch parent", os.Symlink(t.TempDir(), parent))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("redirected scratch parent accepted")
	}
}
