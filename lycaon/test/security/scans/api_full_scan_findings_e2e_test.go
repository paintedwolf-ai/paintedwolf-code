package scans

import (
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestAPIFullScanBundledFindingsE2E(t *testing.T) {
	projectDir := security.ScanFixtureDir(t)

	t.Run("secret_category_single_engine", func(t *testing.T) {
		h := wiring.BuildForTest(t, wiring.WithBundledScanners())
		h.Start(t)
		project := security.CreateProjectHTTP(t, h.Server, projectDir)
		security.AssertScansPerEngine(t, security.RunFullScan(t, h.Server, project.ID, wire.ScanCategorySecret), map[string]security.EngineScanExpect{
			"lycaon-secrets": {MinFindings: 1, WantFile: "secrets.env"},
		})
	})

	t.Run("every_engine_finds_what_it_finds_alone", func(t *testing.T) {
		if testing.Short() {
			t.Skip("bundled full scan E2E skipped in -short")
		}
		h := wiring.BuildForTest(t, wiring.WithBundledScanners())
		// Clear test-mode scanner suppression.
		t.Setenv("LYCAON_TEST", "")
		skipIfOpenGrepUnavailable(t)
		h.Start(t)
		project := security.CreateProjectHTTP(t, h.Server, projectDir)

		want := map[string]security.EngineScanExpect{
			"lycaon-secrets": {MinFindings: 1, WantFile: "secrets.env"},
			"lycaon-sca":     {MinFindings: 1, WantFile: "package-lock.json"},
			"lycaon-sast":    {MinFindings: 1, WantFile: "vuln.go"},
		}
		for _, category := range []wire.ScanCategory{wire.ScanCategorySecret, wire.ScanCategorySCA, wire.ScanCategorySAST} {
			for _, alone := range security.RunFullScan(t, h.Server, project.ID, category) {
				expect, ok := want[alone.ScannerID]
				if !ok {
					t.Fatalf("category %s ran %s", category, alone.ScannerID)
				}
				expect.MinFindings = max(expect.MinFindings, alone.FindingsCount)
				want[alone.ScannerID] = expect
			}
		}
		security.AssertScansPerEngine(t, security.RunFullScan(t, h.Server, project.ID), want)
	})
}
