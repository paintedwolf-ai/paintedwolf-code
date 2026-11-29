package confine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestControlPlaneAccessBindsExactEntryAndAccess(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	target := filepath.Join(state, "authority")
	testutil.FailErr(t, "create synthetic state file", os.WriteFile(target, []byte("state"), 0o600))
	scope := ControlPlaneAccessScope{}

	binding, err := CaptureControlPlaneAccess(target, AccessRead, scope)
	testutil.FailErr(t, "bind exact read", err)
	if binding.Subject != ControlPlaneStateTree || binding.Access != AccessRead || binding.EntryIdentity == "" {
		t.Fatalf("unexpected binding %+v", binding)
	}
	testutil.FailErr(t, "validate unchanged entry", binding.Validate(scope))
	moved := filepath.Join(state, "moved")
	testutil.FailErr(t, "retain original inode", os.Rename(target, moved))
	testutil.FailErr(t, "replace entry", os.WriteFile(target, []byte("state"), 0o600))
	if err := binding.Validate(scope); err == nil {
		t.Fatal("replacement inode matched the review")
	}

	link := filepath.Join(state, "link")
	testutil.FailErr(t, "symlink fixture", os.Symlink(target, link))
	if _, err := CaptureControlPlaneAccess(link, AccessRead, scope); err == nil {
		t.Fatal("a symbolic link was reviewable as an exact file")
	}
	if _, err := CaptureControlPlaneAccess(state, AccessRead, scope); err == nil {
		t.Fatal("a state folder was reviewable as an exact file")
	}
}

func TestControlPlaneAccessBindsAbsentWriteToItsParent(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	parent := filepath.Join(state, "parent")
	testutil.FailErr(t, "create parent", os.Mkdir(parent, 0o700))
	target := filepath.Join(parent, "pending")
	scope := ControlPlaneAccessScope{}
	binding, err := CaptureControlPlaneAccess(target, AccessWrite, scope)
	testutil.FailErr(t, "bind absent write", err)
	if binding.EntryIdentity != "" || binding.ParentIdentity == "" {
		t.Fatalf("unexpected absent-write binding %+v", binding)
	}
	testutil.FailErr(t, "validate still-absent entry", binding.Validate(scope))
	testutil.FailErr(t, "retain original parent", os.Rename(parent, parent+"-retired"))
	testutil.FailErr(t, "replace parent", os.Mkdir(parent, 0o700))
	if err := binding.Validate(scope); err == nil {
		t.Fatal("replacement parent matched reviewed creation")
	}
}

func TestControlPlaneAccessDistinguishesRecoveryViewAndOwnedScratch(t *testing.T) {
	state, project := t.TempDir(), t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	roots := ControlPlaneAccessScope{
		Roots:          []string{project},
		View:           ViewBoundary{DeniedPaths: []string{filepath.Join(state, "view")}},
		SessionScratch: filepath.Join(state, "workspace"),
	}
	for path, want := range map[string]ControlPlaneSubject{
		filepath.Join(settingsoverlay.RecoveryDir(project), "record"): ControlPlaneProjectRecovery,
		filepath.Join(state, "view", "entry"):                         ControlPlaneViewStorage,
		filepath.Join(state, "workspace", "entry"):                    "",
		filepath.Join(project, "ordinary"):                            "",
	} {
		testutil.FailErr(t, "create target directory", os.MkdirAll(filepath.Dir(path), 0o700))
		binding, err := CaptureControlPlaneAccess(path, AccessWrite, roots)
		if want == "" {
			if err == nil {
				t.Errorf("%s was reviewable as %+v", path, binding)
			}
			continue
		}
		testutil.FailErr(t, "bind protected subject", err)
		if binding.Subject != want {
			t.Errorf("%s = %s, want %s", path, binding.Subject, want)
		}
	}
}

func TestControlPlaneAncestorPinsProtectEntriesOnly(t *testing.T) {
	home := filepath.Join(fspath.CanonicalPath(t.TempDir()), "home")
	config := filepath.Join(home, ".config")
	state := filepath.Join(config, "paintedwolf")
	other := filepath.Join(config, "other-app")
	pins := controlPlaneAncestorPins([]string{home, other}, []string{state, filepath.Join(config, "workers")})
	if want := []string{home, config}; !slices.Equal(pins, want) {
		t.Fatalf("pins = %v, want %v", pins, want)
	}
	rules := FilesystemRules{}
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{home}, "")})
	rules.add(fsRule{op: opUnlink, matches: literalMatches(pins, FloorControlPlane)})
	for _, path := range pins {
		got := routeRefusal(rules, "file-write-unlink", path, false)
		if got.Layer != FloorControlPlane {
			t.Errorf("unlink %q routes to %v, want %v", path, got.Layer, FloorControlPlane)
		}
		if verdict := rules.Verdict(AccessWrite, path); !verdict.Allowed {
			t.Errorf("ordinary write to %q refused by %v", path, verdict.Layer)
		}
	}
	for _, path := range []string{other, filepath.Join(config, ".config")} {
		if got := routeRefusal(rules, "file-write-unlink", path, false); got.Layer != "" {
			t.Errorf("unlink %q refused by %v", path, got.Layer)
		}
	}
}
