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

func TestOutsideRecordingPolicyDecisionsAndProtections(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "custom-xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	configDir := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	scratchDir := filepath.Join(configDir, "scratch", "sess-1")

	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath catalog", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	prevKeys := confine.SetKeyMaterialPathsSource(func() []string {
		return []string{"~/.ssh/", "~/.local/share/keyrings/"}
	})
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(prevKeys) })

	shareDir := filepath.Join(home, ".local", "share")
	for _, dir := range []string{
		filepath.Join(shareDir, "my-project", "keyrings"),
		filepath.Join(shareDir, "my-project", "pki"),
		filepath.Join(shareDir, "my-project", "cache"),
		filepath.Join(shareDir, "paintedwolf-user-notes"),
		filepath.Join(shareDir, "keyrings"),
		filepath.Join(shareDir, "pki"),
		filepath.Join(shareDir, "pnpm", "store"),
		filepath.Join(xdgData, "my-app"),
		filepath.Join(xdgData, "NuGet", "http-cache"),
		filepath.Join(home, ".ssh"),
		scratchDir,
	} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	escapeLink := filepath.Join(shareDir, "my-project", "escape-keys")
	testutil.FailErr(t, "symlink escape", os.Symlink(filepath.Join(shareDir, "keyrings"), escapeLink))

	policy := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{SessionScratch: scratchDir})

	// Explicit strict descendants under user data roots are allowed.
	for _, allowed := range []string{
		filepath.Join(shareDir, "my-project"),
		filepath.Join(shareDir, "my-project", "app.log"),
		filepath.Join(shareDir, "my-project", "keyrings", "note.txt"),
		filepath.Join(shareDir, "my-project", "pki", "note.txt"),
		filepath.Join(shareDir, "my-project", "cache", "note.txt"),
		filepath.Join(shareDir, "paintedwolf-user-notes"),
		filepath.Join(shareDir, "paintedwolf-user-notes", "todo.md"),
		filepath.Join(xdgData, "my-app"),
		filepath.Join(xdgData, "my-app", "data.json"),
	} {
		if d := policy.Decide(allowed, true); !d.Allowed {
			t.Errorf("Decide(%q, explicit=true) = %+v, want Allowed", allowed, d)
		}
		// Non-explicit (ambient/prior grant) access under user data roots is excluded.
		if d := policy.Decide(allowed, false); d.Allowed || d.Reason != confine.OutsideRecordingExcludedDataNotExplicit {
			t.Errorf("Decide(%q, explicit=false) = %+v, want data_not_explicit", allowed, d)
		}
	}

	// Session scratch inside control plane has ONLY control-plane restriction removed.
	if d := policy.Decide(filepath.Join(scratchDir, "out.txt"), false); !d.Allowed {
		t.Errorf("Decide(session scratch) = %+v, want Allowed", d)
	}
	if d := policy.Decide(filepath.Join(configDir, "db.sqlite"), true); d.Allowed {
		t.Errorf("Decide(control plane) = %+v, want excluded", d)
	}

	// Broad data roots, protected paths, package stores, caches, state, and symlink escapes must be rejected even when explicit=true.
	for _, denied := range []string{
		shareDir,
		xdgData,
		filepath.Join(shareDir, "keyrings"),
		filepath.Join(shareDir, "keyrings", "login.keyring"),
		filepath.Join(shareDir, "pki"),
		filepath.Join(shareDir, "pki", "nssdb", "cert9.db"),
		filepath.Join(shareDir, "pnpm", "store"),
		filepath.Join(shareDir, "pnpm", "store", "v3", "pkg"),
		filepath.Join(xdgData, "NuGet", "http-cache", "pkg"),
		filepath.Join(home, ".cache", "foo"),
		filepath.Join(home, ".local", "state", "foo"),
		filepath.Join(home, ".ssh", "id_rsa"),
		configDir,
		escapeLink,
		filepath.Join(escapeLink, "secret"),
	} {
		if d := policy.Decide(denied, true); d.Allowed {
			t.Errorf("Decide(%q, explicit=true) = %+v, want excluded", denied, d)
		}
	}

	// Broad parent (~) omits user data, state, cache, and protected roots on all platforms.
	omits := policy.OmissionsFor(home)
	for _, wantOmit := range []string{shareDir, xdgData, filepath.Join(home, ".local", "state"), filepath.Join(home, ".cache"), configDir} {
		if !slices.Contains(omits, wantOmit) {
			t.Errorf("OmissionsFor(%q) missing %q (got %v)", home, wantOmit, omits)
		}
	}
}

func TestOutsideRecordingPolicyFailsClosedWithoutPolicy(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	prev := confine.SetProtectedObservationPathsSource(nil)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	target := filepath.Join(home, ".local", "share", "my-project")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
	policy := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if d := policy.Decide(target, true); d.Allowed || d.Reason != confine.OutsideRecordingExcludedPolicyMissing {
		t.Fatalf("Decide(%q) without policy = %+v, want policy_missing", target, d)
	}
}

func TestXDGDataHomeCollisionWithProtectedRootRejected(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prev := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	cacheDir := filepath.Join(home, ".cache")
	testutil.FailErr(t, "mkdir cache", os.MkdirAll(filepath.Join(cacheDir, "app"), 0o700))
	t.Setenv("XDG_DATA_HOME", cacheDir)
	policy := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if d := policy.Decide(filepath.Join(cacheDir, "app"), true); d.Allowed {
		t.Fatalf("XDG_DATA_HOME colliding with ~/.cache must not be eligible: %+v", d)
	}

	wholeTemp := fspath.CanonicalPath(t.TempDir())
	t.Setenv("TMPDIR", wholeTemp)
	t.Setenv("XDG_DATA_HOME", wholeTemp)
	policy2 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if d := policy2.Decide(filepath.Join(wholeTemp, "app"), true); d.Allowed {
		t.Fatalf("XDG_DATA_HOME colliding with shared temp root must not be eligible: %+v", d)
	}
}

func TestNestedUserDataRootsExcludeEqualityBeforeStrictDescendant(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prev := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	// Case 1: XDG_DATA_HOME nested inside ~/.local/share.
	share := filepath.Join(home, ".local", "share")
	nestedXDG := filepath.Join(share, "custom-xdg")
	nestedChild := filepath.Join(nestedXDG, "my-project")
	testutil.FailErr(t, "mkdir nested child", os.MkdirAll(nestedChild, 0o700))
	t.Setenv("XDG_DATA_HOME", nestedXDG)

	p1 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if d := p1.Decide(share, true); d.Allowed || d.Reason != confine.OutsideRecordingExcludedDataRoot {
		t.Fatalf("outer data root = %+v, want data_root", d)
	}
	if d := p1.Decide(nestedXDG, true); d.Allowed || d.Reason != confine.OutsideRecordingExcludedDataRoot {
		t.Fatalf("nested XDG_DATA_HOME = %+v, want data_root (must not be allowed as child of ~/.local/share)", d)
	}
	if d := p1.Decide(nestedChild, true); !d.Allowed {
		t.Fatalf("strict child of nested XDG_DATA_HOME = %+v, want Allowed", d)
	}
	if omits := p1.OmissionsFor(home); !slices.Contains(omits, share) || !slices.Contains(omits, nestedXDG) {
		t.Fatalf("OmissionsFor(home) = %v, want both %s and %s", omits, share, nestedXDG)
	}

	// Case 2: Reverse nesting — ~/.local/share nested inside XDG_DATA_HOME (~/.local).
	localDir := filepath.Join(home, ".local")
	t.Setenv("XDG_DATA_HOME", localDir)
	p2 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if d := p2.Decide(localDir, true); d.Allowed || d.Reason != confine.OutsideRecordingExcludedDataRoot {
		t.Fatalf("outer XDG_DATA_HOME = %+v, want data_root", d)
	}
	if d := p2.Decide(share, true); d.Allowed || d.Reason != confine.OutsideRecordingExcludedDataRoot {
		t.Fatalf("nested ~/.local/share = %+v, want data_root", d)
	}
	if d := p2.Decide(nestedChild, true); !d.Allowed {
		t.Fatalf("strict child under reverse-nested data root = %+v, want Allowed", d)
	}
}
