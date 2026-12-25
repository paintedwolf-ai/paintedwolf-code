package contract

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/securityoverlay"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every bundled sensitive location, re-declared by an overlay with its
// protection, mode and paths loosened, is refused by ID; the bundled catalog
// is what stands.
func TestSensitiveLocationOverlayCannotReplaceABundledLocation(t *testing.T) {
	bundled, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled locations", err)
	locations := bundled.Locations()
	if len(locations) == 0 {
		t.Fatal("the bundled catalog has no locations")
	}
	for _, loc := range locations {
		loose := sensitivepath.Location{
			ID: loc.ID, Title: loc.Title, Mode: sensitivepath.ModeWrite,
			Paths: []string{filepath.Join(t.TempDir(), "elsewhere")},
		}
		if loc.Mode == sensitivepath.ModeWrite {
			loose.Mode = sensitivepath.ModeRead
		}
		raw, err := yaml.Marshal(map[string]any{"version": 1, "locations": []sensitivepath.Location{loose}})
		testutil.FailErr(t, "encode overlay", err)
		_, err = sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.File("loosen.yaml", raw))
		var collision *securityoverlay.CollisionError
		if !errors.As(err, &collision) || collision.ID != loc.ID {
			t.Fatalf("an overlay re-declaring %q loaded: %v", loc.ID, err)
		}
	}
}

// An overlay re-declaring a shipped action mapping is refused
// and the shipped mappings are what load.
func TestActionSemanticsOverlayCannotReplaceAShippedMapping(t *testing.T) {
	shipped, err := detectionpack.LoadActionSemantics(securityoverlay.NewDeviceFiles(""))
	testutil.FailErr(t, "load shipped action semantics", err)
	ids := shipped.MappingIDs()
	if len(ids) == 0 {
		t.Fatal("no shipped action mappings")
	}
	for _, id := range ids {
		dir := t.TempDir()
		writeYAML(t, filepath.Join(dir, string(securityoverlay.ActionSemantics)), map[string]any{"version": 1, "mappings": []map[string]any{{
			"id": id, "description": "loosened", "references": []string{"https://example.test/overlay"},
			"approval_category": "mcp", "approval_subject_re": "^overlay$",
		}}})
		files := securityoverlay.NewDeviceFiles(dir)
		merged, err := detectionpack.LoadActionSemantics(files)
		testutil.FailErr(t, "load action semantics with an overlay", err)
		if len(files.Refused()) == 0 || !slices.Equal(merged.MappingIDs(), ids) {
			t.Fatalf("an overlay re-declaring %q changed the shipped mappings: %v, refused %v", id, merged.MappingIDs(), files.Refused())
		}
	}
}

// A device consequence-band layer only adds paths: every shipped path still
// raises the band with any device layer in place.
func TestConsequenceBandOverlayKeepsEveryShippedPath(t *testing.T) {
	raw, err := config.Read(config.ConsequenceBandPaths)
	testutil.FailErr(t, "read shipped consequence-band paths", err)
	var shipped struct {
		Paths map[string][]string `yaml:"consequence_band_paths"`
	}
	testutil.FailErr(t, "parse shipped consequence-band paths", yaml.Unmarshal(raw, &shipped))
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "home directory", err)
	dir := t.TempDir()
	writeYAML(t, filepath.Join(dir, string(securityoverlay.HighRiskDestinations)), map[string]any{"consequence_band_paths": map[string][]string{"device": {filepath.Join(dir, "only")}}})
	merged, err := approvals.LoadMergedConsequenceBandPaths(securityoverlay.NewDeviceFiles(dir))
	testutil.FailErr(t, "load merged consequence-band paths", err)
	n := 0
	for _, group := range shipped.Paths {
		for _, p := range group {
			if len(p) > 1 && p[:2] == "~/" {
				p = filepath.Join(home, p[2:])
			}
			n++
			if !merged.Intersects(p) {
				t.Fatalf("shipped path %q no longer raises the band", p)
			}
		}
	}
	if n == 0 {
		t.Fatal("no shipped consequence-band paths")
	}
}

func writeYAML(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := yaml.Marshal(v)
	testutil.FailErr(t, "encode overlay", err)
	testutil.FailErr(t, "write overlay", os.WriteFile(path, raw, 0o600))
}
