package confine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
)

func credentialStoreFixture(t *testing.T) (dir, target string) {
	t.Helper()
	home := t.TempDir()
	dir = filepath.Join(home, ".docker")
	if err := os.MkdirAll(filepath.Join(dir, "cli-plugins"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return dir, filepath.Join(dir, "config.json")
}

func TestProtectedFileGrantCoversOnlyTheApprovedFile(t *testing.T) {
	dir, _ := credentialStoreFixture(t)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	target := filepath.Join(resolved, "config.json")
	rules := FilesystemRules{rules: []fsRule{protectedGrantRule([]ProtectedPathGrant{{ResolvedPath: target}})}}
	if !rules.Verdict(AccessWrite, target).Allowed {
		t.Fatalf("rules do not cover approved file %q", target)
	}
	for _, path := range []string{
		filepath.Join(resolved, ".tmp-config.json2451927"),
		filepath.Join(resolved, "config.json.lock"),
		filepath.Join(resolved, "config.json.bak"),
		filepath.Join(resolved, "config.json1234567"),
		filepath.Join(resolved, "cli-plugins", "docker-buildx"),
		filepath.Join(resolved, "cli-plugins", "config.json"),
		filepath.Join(resolved, "contexts", "meta", "config.json"),
		filepath.Join(resolved, "trust", "config.json"),
		filepath.Join(resolved, "daemon.json"),
		filepath.Join(filepath.Dir(resolved), ".ssh", "config.json"),
	} {
		if rules.Verdict(AccessWrite, path).Allowed {
			t.Errorf("grant covers unapproved path %q", path)
		}
	}
}

func TestProtectedGrantAppliesForAFileThatDoesNotExistYet(t *testing.T) {
	_, target := credentialStoreFixture(t)

	grant := NewProtectedPathGrant(target)
	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{grant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 1 || len(dropped) != 0 {
		t.Fatalf("applied=%d dropped=%+v; the first login on a machine creates this file", len(applied), dropped)
	}
	if applied[0].Subtree {
		t.Fatal("a missing file resolved to a subtree grant")
	}
}

// The repoint attack sockets already defend against, in its filesystem form:
// between approval and use the file becomes a symlink somewhere else.
func TestProtectedGrantIsDroppedWhenTheTargetBecomesASymlink(t *testing.T) {
	dir, target := credentialStoreFixture(t)
	grant := NewProtectedPathGrant(target)

	elsewhere := filepath.Join(filepath.Dir(dir), "authorized_keys")
	if err := os.WriteFile(elsewhere, []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Symlink(elsewhere, target); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{grant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 0 {
		t.Fatal("a repointed protected file was still granted")
	}
	if len(dropped) != 1 || dropped[0].Reason != ProtectedDropIsSymlink {
		t.Fatalf("dropped = %+v, want a symlink drop", dropped)
	}
}

// A directory approval covers its subtree; a file approval whose target became
// a directory is repointed authority.
func TestProtectedGrantDirectorySemantics(t *testing.T) {
	dir, target := credentialStoreFixture(t)

	subtree := NewProtectedPathGrant(dir + string(filepath.Separator))
	if !subtree.Subtree {
		t.Fatalf("directory approval %q did not resolve to a subtree grant", dir)
	}
	if fileStyle := NewProtectedPathGrant(dir); fileStyle.Subtree {
		t.Fatalf("path %q without trailing separator must not infer subtree via Lstat", dir)
	}
	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{subtree})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 1 || len(dropped) != 0 {
		t.Fatalf("applied=%d dropped=%+v, want the approved directory subtree", len(applied), dropped)
	}

	fileGrant := NewProtectedPathGrant(target)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	applied, dropped, err = validateProtectedPathGrants([]ProtectedPathGrant{fileGrant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 0 || len(dropped) != 1 || dropped[0].Reason != ProtectedDropRepointed {
		t.Fatalf("applied=%d dropped=%+v, want a repointed drop for file-approval-turned-directory", len(applied), dropped)
	}
}

func TestProtectedGrantRefusesRelativePaths(t *testing.T) {
	grant := ProtectedPathGrant{ApprovedPath: ".docker/config.json", ResolvedPath: ".docker/config.json"}
	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{grant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 0 || len(dropped) != 1 || dropped[0].Reason != ProtectedDropNotAbsolute {
		t.Fatalf("applied=%d dropped=%+v, want a not-absolute drop", len(applied), dropped)
	}
}

func TestProtectedGrantCannotOverrideControlPlane(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	target := filepath.Join(configDir, "approvals.yaml")
	grant := NewProtectedPathGrant(target)
	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{grant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 0 || len(dropped) != 1 || dropped[0].Reason != ProtectedDropControlPlane {
		t.Fatalf("applied=%d dropped=%+v, want a control-plane drop", len(applied), dropped)
	}
}

// An approved key-material file is a valid transaction: the ask named it, the
// grant punches exactly it.
func TestProtectedGrantAppliesToApprovedKeyMaterial(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(sshDir, "authorized_keys")

	grant := NewProtectedPathGrant(target)
	applied, dropped, err := validateProtectedPathGrants([]ProtectedPathGrant{grant})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(applied) != 1 || len(dropped) != 0 {
		t.Fatalf("applied=%d dropped=%+v, want the approved key-material file", len(applied), dropped)
	}
}

// The read floor denies key material; an approved read grant punches exactly
// the declared file back through.
func TestProfileReadDeniesKeyMaterialWithGrantPunch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf"))
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	key := filepath.Join(sshDir, "id_ed25519")
	otherKey := filepath.Join(sshDir, "id_rsa")

	c := Confinement{
		Roots:               []string{t.TempDir()},
		ProtectedReadGrants: []ProtectedPathGrant{NewProtectedPathGrant(key)},
	}
	rules := BoundaryOf(&c).Filesystem
	if v := rules.Verdict(AccessRead, fspath.CanonicalPath(otherKey)); v.Allowed || v.Layer != FloorReadKeyMaterial {
		t.Fatalf("ungranted key read verdict = %+v, want FloorReadKeyMaterial deny", v)
	}
	if v := rules.Verdict(AccessRead, fspath.CanonicalPath(key)); !v.Allowed {
		t.Fatalf("approved read grant must punch the exact file, got %+v", v)
	}
}

// TestSplitTaskOverlayRoutesProtectedPaths checks that SplitChatOverlay
// routes protected classifications to exact punches and leaves ordinary
// approvals as plain overlay roots.
func TestSplitTaskOverlayRoutesProtectedPaths(t *testing.T) {
	prevStores := credentialStorePathsSource.Load()
	prevFloor := keyMaterialSource.Load()
	SetCredentialStorePathsSource(func() []string { return credentialStorePathFixture })
	SetKeyMaterialSource(func() KeyMaterial { return KeyMaterial{Paths: []string{"~/.ssh/"}} })
	t.Cleanup(func() {
		credentialStorePathsSource.Store(prevStores)
		keyMaterialSource.Store(prevFloor)
	})

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	ordinary := filepath.Join(home, "go", "pkg", "mod")
	store := filepath.Join(home, ".netrc")
	keyFile := filepath.Join(home, ".ssh", "authorized_keys")

	roots, protected := SplitChatOverlay([]string{ordinary, store, keyFile})
	if len(roots) != 1 || roots[0] != ordinary {
		t.Fatalf("roots = %v, want only the ordinary path", roots)
	}
	if len(protected) != 2 {
		t.Fatalf("protected = %+v, want the store and the key-material file", protected)
	}
	for _, g := range protected {
		if g.ApprovedPath != store && g.ApprovedPath != keyFile {
			t.Errorf("unexpected protected grant %+v", g)
		}
	}
}
