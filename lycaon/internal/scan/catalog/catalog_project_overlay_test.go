package catalog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestProjectScannerOverlayReadsEarlierReleasesFile(t *testing.T) {
	off, on := false, true
	// Earlier releases wrote whole entries, so each row carries empty categories
	// and a runtime of zeros.
	written, err := yaml.Marshal(ScannerConfig{Scanners: []ScannerEntry{
		{ID: "lycaon-sast", Enabled: &off}, {ID: " lycaon-sast ", Enabled: &on}, {ID: "lycaon-sca", Enabled: &on},
	}})
	testutil.FailErr(t, "write as an earlier release", err)
	path := filepath.Join(t.TempDir(), "scanners.yaml")
	testutil.FailErr(t, "seed overlay", os.WriteFile(path, written, 0o600))
	overlay, err := loadProjectScannerOverlay(path)
	testutil.FailErr(t, "read earlier file", err)
	testutil.FailErr(t, "turn scanner on", setScannerEnabledInOverlay(overlay.config, "lycaon-sast", true, true))
	testutil.FailErr(t, "save", overlay.save(path))
	merged, rejected, err := MergeScannerCatalog(&ScannerConfig{Scanners: []ScannerEntry{}}, nil, mustLoadOverlay(t, path), MergeOptions{})
	testutil.FailErr(t, "merge", err)
	if len(merged) != 0 || len(rejected) != 2 {
		t.Fatalf("saved rows = %+v, want one row per scanner", rejected)
	}
	for _, row := range mustLoadOverlay(t, path).Scanners {
		if !row.EnabledOrDefault() {
			t.Fatalf("row %q stayed off after it was turned on", row.ID)
		}
	}

	testutil.FailErr(t, "seed real categories", os.WriteFile(path, []byte("scanners:\n  - id: a\n    enabled: true\n    categories: [sast]\n"), 0o600))
	if _, err := loadProjectScannerOverlay(path); err == nil {
		t.Fatal("a project row that sets categories was accepted")
	}
}

func mustLoadOverlay(t *testing.T, path string) *ScannerConfig {
	t.Helper()
	cfg, err := LoadUserScannerOverlay(path)
	testutil.FailErr(t, "load overlay", err)
	return cfg
}

func TestProjectScannerOverlayKeepsAFileChangedAfterTheCheck(t *testing.T) {
	const checked = "scanners:\n  - id: lycaon-sast\n    enabled: false\n"
	const edited = "scanners:\n  - id: lycaon-sast\n    enabled: false\n# note\n"
	for _, tc := range []struct {
		name, before string
		act          func(projectScannerOverlay, string) error
	}{
		{"reset", checked, projectScannerOverlay.remove},
		{"save", checked, projectScannerOverlay.save},
		{"first save", "", func(overlay projectScannerOverlay, path string) error {
			on := true
			overlay.config.Scanners = []ScannerEntry{{ID: "lycaon-sca", Enabled: &on}}
			return overlay.save(path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scanners.yaml")
			if tc.before != "" {
				testutil.FailErr(t, "seed overlay", os.WriteFile(path, []byte(tc.before), 0o600))
			}
			overlay, err := loadProjectScannerOverlay(path)
			testutil.FailErr(t, "check overlay", err)
			testutil.FailErr(t, "edit after the check", os.WriteFile(path, []byte(edited), 0o600))
			if err := tc.act(overlay, path); err == nil {
				t.Fatal("a changed file was replaced without notice")
			}
			after, err := os.ReadFile(path)
			testutil.FailErr(t, "read edited overlay", err)
			if string(after) != edited {
				t.Fatalf("edited overlay = %q", after)
			}
			overlay, err = loadProjectScannerOverlay(path)
			testutil.FailErr(t, "check again", err)
			testutil.FailErr(t, "act on the current file", tc.act(overlay, path))
		})
	}
}
