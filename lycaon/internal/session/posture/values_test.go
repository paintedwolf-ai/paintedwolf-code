package posture

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPostureValidationMatchesAllSessionPostureValues(t *testing.T) {
	all := api.AllSessionPostureValues()
	if len(all) == 0 {
		t.Fatal("AllSessionPostureValues returned empty slice")
	}
	for _, p := range all {
		if !Valid(p) {
			t.Errorf("Valid(%q) = false, want true", p)
		}
		if !ValidSessionPosture(" " + string(p) + " ") {
			t.Errorf("ValidSessionPosture(%q) = false, want true", p)
		}
	}
	for _, bad := range []api.SessionPosture{"", "bogus", " " + all[0] + " "} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true, want false", bad)
		}
	}
	if ValidSessionPosture("bogus") || ValidSessionPosture("") {
		t.Error("ValidSessionPosture accepted invalid posture")
	}
}

func TestPostureCatalogPropertiesCoverEveryPosture(t *testing.T) {
	entries, err := LoadCatalog()
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	for _, p := range api.AllSessionPostureValues() {
		entry, ok := entries[p]
		if !ok {
			t.Fatalf("missing catalog entry for %q", p)
		}
		tmpl, err := SurfaceTemplate(p)
		if err != nil || tmpl == "" || tmpl != entry.SurfaceTemplate {
			t.Errorf("SurfaceTemplate(%q) = %q, %v; want %q", p, tmpl, err, entry.SurfaceTemplate)
		}
		req, err := RequiresAgent(p)
		if err != nil || req != entry.RequiresAgent {
			t.Errorf("RequiresAgent(%q) = %v, %v; want %v", p, req, err, entry.RequiresAgent)
		}
	}
	if req, err := RequiresAgent(""); err != nil || req {
		t.Errorf(`RequiresAgent("") = %v, %v; want false, nil`, req, err)
	}
	if req, err := RequiresAgent(api.SessionPosture("bogus")); err == nil || !req {
		t.Errorf(`RequiresAgent("bogus") = %v, %v; want true, error`, req, err)
	}
	if tmpl, err := SurfaceTemplate(api.SessionPosture("bogus")); err == nil || tmpl != "" {
		t.Errorf(`SurfaceTemplate("bogus") = %q, %v; want "", error`, tmpl, err)
	}
}

func TestPostureCatalogFollowsBundledSourceChanges(t *testing.T) {
	original, err := LoadCatalog()
	testutil.FailErr(t, "load original posture catalog", err)
	t.Run("mutable source", func(t *testing.T) {
		file := &fstest.MapFile{Data: []byte("postures: {}\n")}
		configtest.Use(t, fstest.MapFS{config.SessionPostures.String(): file})
		for _, id := range api.AllSessionPostureValues() {
			if requires, err := RequiresAgent(id); err == nil || !requires {
				t.Fatalf("missing catalog granted %q: requires=%v err=%v", id, requires, err)
			}
		}
		for _, requires := range []bool{true, false} {
			var data strings.Builder
			data.WriteString("postures:\n")
			for _, id := range api.AllSessionPostureValues() {
				fmt.Fprintf(&data, "  %q:\n    surface_template: fixture\n    requires_agent: %t\n", id, requires)
			}
			file.Data = []byte(data.String())
			for _, id := range api.AllSessionPostureValues() {
				if got, err := RequiresAgent(id); err != nil || got != requires {
					t.Fatalf("updated posture %q: requires=%v err=%v, want %v", id, got, err, requires)
				}
			}
		}
	})
	for id, entry := range original {
		if got, err := RequiresAgent(id); err != nil || got != entry.RequiresAgent {
			t.Fatalf("restored posture %q: requires=%v err=%v, want %v", id, got, err, entry.RequiresAgent)
		}
	}
}

func TestDecodeCatalogRejectsDuplicateTrimmedPosture(t *testing.T) {
	raw := []byte("postures:\n  vet:\n    label: First\n  \"vet \":\n    label: Second\n")
	if _, err := DecodeCatalog(raw, "test"); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("DecodeCatalog duplicate trimmed key error = %v, want duplicate posture error", err)
	}
}
