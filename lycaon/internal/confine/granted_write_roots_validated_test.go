package confine_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every request validates write grants at the confinement boundary.
func TestDefaultConfinementValidatesGrantedWriteRoots(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	testutil.RequireConfinement(t, confine.Available())

	// A sane request with only an attached root confines normally.
	if _, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj"}}); !on {
		t.Fatal("a plain attached root must confine")
	}

	// A reviewed ancestor confines normally and retains the state-tree write floor.
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "home dir", err)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	c, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj"}, GrantedWriteRoots: []string{home}})
	if !on {
		t.Fatal("reviewed state ancestor failed to confine")
	}
	path := filepath.Join(home, ".config", "fixture-state", "approvals.yaml")
	if got := confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, path); got.Allowed || got.Layer != confine.FloorControlPlane {
		t.Fatalf("state write floor after ancestor approval: %+v", got)
	}

	if _, on := confine.DefaultConfinement(confine.Request{
		Roots:             []string{"/proj"},
		GrantedWriteRoots: []string{"relative/not/absolute"},
	}); on {
		t.Fatal("a non-absolute granted write root must refuse confinement")
	}
}

func TestOutsideRecordingPolicyLocationIndependentParity(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	configDir := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	scratchDir := filepath.Join(configDir, "scratch", "sess-1")

	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath catalog", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	prevKeys := confine.SetKeyMaterialPathsSource(func() []string {
		return []string{"~/.ssh/"}
	})
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(prevKeys) })

	ordinaryDir := filepath.Join(home, "work-ordinary", "target-a")
	sameBasenameDir := filepath.Join(home, "unrelated-parent", "secrets")
	xdgTarget := filepath.Join(xdgData, "target-b")
	for _, dir := range []string{
		ordinaryDir,
		sameBasenameDir,
		xdgTarget,
		protectedVault,
		filepath.Join(xdgData, "pnpm", "store"),
		filepath.Join(xdgData, "NuGet", "http-cache"),
		filepath.Join(home, ".ssh"),
		scratchDir,
	} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	escapeLink := filepath.Join(ordinaryDir, "escape-vault")
	testutil.FailErr(t, "symlink escape", os.Symlink(protectedVault, escapeLink))

	policy := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{SessionScratch: scratchDir})

	// Location-independent parity: ordinary, same-basename in unrelated parent,
	// configured XDG_DATA_HOME, and session scratch all decide identically.
	for _, allowed := range []string{
		ordinaryDir,
		filepath.Join(ordinaryDir, "out.log"),
		sameBasenameDir,
		filepath.Join(sameBasenameDir, "note.txt"),
		xdgTarget,
		filepath.Join(xdgTarget, "data.json"),
		filepath.Join(scratchDir, "out.txt"),
	} {
		if d := policy.Decide(allowed); !d.Allowed {
			t.Errorf("Decide(%q) = %+v, want Allowed", allowed, d)
		}
	}

	// Protected catalogs, narrow package stores, caches, state, control plane,
	// and symlink escapes stay excluded everywhere.
	for _, denied := range []string{
		protectedVault,
		filepath.Join(protectedVault, "token.dat"),
		filepath.Join(xdgData, "pnpm", "store"),
		filepath.Join(xdgData, "pnpm", "store", "v3", "pkg"),
		filepath.Join(xdgData, "NuGet", "http-cache", "pkg"),
		filepath.Join(home, ".cache", "foo"),
		filepath.Join(home, ".local", "state", "foo"),
		filepath.Join(home, ".ssh", "id_rsa"),
		configDir,
		filepath.Join(configDir, "db.sqlite"),
		escapeLink,
		filepath.Join(escapeLink, "secret"),
	} {
		if d := policy.Decide(denied); d.Allowed {
			t.Errorf("Decide(%q) = %+v, want excluded", denied, d)
		}
	}

	// Broad parent (~) omits caches, state, narrow stores, and protected roots,
	// NOT a blanket data-home category.
	omits := policy.OmissionsFor(home)
	for _, wantOmit := range []string{
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".cache"),
		filepath.Join(xdgData, "pnpm", "store"),
		protectedVault,
		configDir,
	} {
		if !slices.Contains(omits, wantOmit) {
			t.Errorf("OmissionsFor(%q) missing %q (got %v)", home, wantOmit, omits)
		}
	}
	if slices.Contains(omits, xdgData) {
		t.Errorf("OmissionsFor(%q) unexpectedly omitted blanket XDG_DATA_HOME %q", home, xdgData)
	}
}

func TestOutsideRecordingPolicyFailsClosedUniformlyWithoutPolicy(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	prev := confine.SetProtectedObservationPathsSource(nil)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	policy := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	for _, target := range []string{
		filepath.Join(home, "work-ordinary", "out.txt"),
		filepath.Join(xdgData, "target-b", "out.txt"),
		filepath.Join(home, "unrelated-parent", "secrets", "out.txt"),
	} {
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(target), 0o700))
		if d := policy.Decide(target); d.Allowed || d.Reason != confine.OutsideRecordingExcludedPolicyMissing {
			t.Fatalf("Decide(%q) without policy = %+v, want policy_missing", target, d)
		}
	}
}

func TestDefaultWriteRootsExcludeBlanketDataHome(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "")
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf-test"))

	roots, err := confine.WriteRootsForBoundary(nil, nil, "")
	testutil.FailErr(t, "WriteRootsForBoundary", err)
	for _, forbidden := range []string{
		xdgData,
		filepath.Join(xdgData, "arbitrary-app"),
	} {
		if confine.PathWithinRoots(forbidden, roots) {
			t.Fatalf("default write roots unexpectedly granted %q (roots=%v)", forbidden, roots)
		}
	}
}
