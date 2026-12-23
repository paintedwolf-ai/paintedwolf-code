package sourcescope_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOutsideRecordingPolicyLocationIndependentParity(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	xdgCache := filepath.Join(home, "cfg-cache")
	t.Setenv("XDG_CACHE_HOME", xdgCache)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg-config"))
	t.Setenv("APPDATA", filepath.Join(home, "cfg-config"))
	userConfigDir, err := os.UserConfigDir()
	testutil.FailErr(t, "user config dir", err)
	residualTelemetry := filepath.Join(userConfigDir, "go", "telemetry")
	configDir := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	scratchDir := filepath.Join(configDir, "scratch", "sess-1")

	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath catalog", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	prevKeys := confine.SetKeyMaterialSource(func() confine.KeyMaterial {
		return confine.KeyMaterial{Paths: []string{"~/.ssh/"}}
	})
	t.Cleanup(func() { confine.SetKeyMaterialSource(prevKeys) })

	ordinaryDir := filepath.Join(home, "work-ordinary", "target-a")
	sameBasenameDir := filepath.Join(home, "unrelated-parent", "secrets")
	xdgTarget := filepath.Join(xdgData, "target-b")
	for _, dir := range []string{
		ordinaryDir,
		sameBasenameDir,
		xdgTarget,
		protectedVault,
		filepath.Join(xdgCache, "pnpm", "store"),
		filepath.Join(xdgCache, "NuGet", "http-cache"),
		residualTelemetry,
		filepath.Join(home, ".ssh"),
		scratchDir,
	} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	residualTelemetry = fspath.CanonicalPath(residualTelemetry)

	escapeLink := filepath.Join(ordinaryDir, "escape-vault")
	testutil.FailErr(t, "symlink escape", os.Symlink(protectedVault, escapeLink))

	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: scratchDir})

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

	// Protected catalogs, OS cache package stores, residual toolchain state,
	// caches, state, control plane, and symlink escapes stay excluded everywhere.
	for _, denied := range []string{
		protectedVault,
		filepath.Join(protectedVault, "token.dat"),
		filepath.Join(xdgCache, "pnpm", "store"),
		filepath.Join(xdgCache, "pnpm", "store", "v3", "pkg"),
		filepath.Join(xdgCache, "NuGet", "http-cache", "pkg"),
		residualTelemetry,
		filepath.Join(residualTelemetry, "local", "counter"),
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

	// Broad parent (~) omits caches, state, residual toolchain state, and
	// protected roots, NOT a blanket data-home category.
	omits := policy.OmissionsFor(home)
	for _, wantOmit := range []string{
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".cache"),
		xdgCache,
		residualTelemetry,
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
	release := sourcescope.RegisterProtectedObservationPathsSource(nil)
	t.Cleanup(func() { _ = release(context.Background()) })

	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	for _, target := range []string{
		filepath.Join(home, "work-ordinary", "out.txt"),
		filepath.Join(xdgData, "target-b", "out.txt"),
		filepath.Join(home, "unrelated-parent", "secrets", "out.txt"),
	} {
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(target), 0o700))
		if d := policy.Decide(target); d.Allowed || d.Reason != sourcescope.OutsideRecordingExcludedPolicyMissing {
			t.Fatalf("Decide(%q) without policy = %+v, want policy_missing", target, d)
		}
	}
}

func TestRegisterProtectedObservationPathsSourceLifecycle(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf-test"))
	ordinary := filepath.Join(home, "work", "out.txt")
	vaultA := filepath.Join(home, "vault-a")
	vaultB := filepath.Join(home, "vault-b")
	for _, dir := range []string{filepath.Dir(ordinary), vaultA, vaultB} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	secretA := filepath.Join(vaultA, "token.dat")
	secretB := filepath.Join(vaultB, "token.dat")

	releaseA := sourcescope.RegisterProtectedObservationPathsSource(func() []string { return []string{vaultA} })
	releaseB := sourcescope.RegisterProtectedObservationPathsSource(func() []string { return []string{vaultB} })
	t.Cleanup(func() {
		_ = releaseB(context.Background())
		_ = releaseA(context.Background())
	})

	// Releasing a superseded owner leaves the live owner's policy intact.
	testutil.FailErr(t, "release A", releaseA(t.Context()))
	policyB := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	if d := policyB.Decide(ordinary); !d.Allowed {
		t.Fatalf("ordinary target under live owner B = %+v, want Allowed", d)
	}
	if d := policyB.Decide(secretB); d.Allowed || d.Reason != sourcescope.OutsideRecordingExcludedProtected {
		t.Fatalf("vault-b target under live owner B = %+v, want protected", d)
	}
	if d := policyB.Decide(secretA); !d.Allowed {
		t.Fatalf("superseded vault-a target under live owner B = %+v, want Allowed", d)
	}

	// Releasing the active owner fails closed.
	testutil.FailErr(t, "release B", releaseB(t.Context()))
	policyAfterRelease := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	for _, target := range []string{ordinary, secretA, secretB} {
		if d := policyAfterRelease.Decide(target); d.Allowed || d.Reason != sourcescope.OutsideRecordingExcludedPolicyMissing {
			t.Fatalf("Decide(%q) after live owner release = %+v, want policy_missing", target, d)
		}
	}

	// Registering an unavailable catalog clears a previously active owner.
	releaseC := sourcescope.RegisterProtectedObservationPathsSource(func() []string { return []string{vaultA} })
	t.Cleanup(func() { _ = releaseC(context.Background()) })
	releaseNil := sourcescope.RegisterProtectedObservationPathsSource(nil)
	t.Cleanup(func() { _ = releaseNil(context.Background()) })
	policyUnavailable := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	for _, target := range []string{ordinary, secretA} {
		if d := policyUnavailable.Decide(target); d.Allowed || d.Reason != sourcescope.OutsideRecordingExcludedPolicyMissing {
			t.Fatalf("Decide(%q) after unavailable catalog = %+v, want policy_missing", target, d)
		}
	}
}
