package confine

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
)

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
