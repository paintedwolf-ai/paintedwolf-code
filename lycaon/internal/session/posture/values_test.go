package posture

import (
	"testing"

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
