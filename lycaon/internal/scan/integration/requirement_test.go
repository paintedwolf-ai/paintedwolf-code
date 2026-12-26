package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An extension's scanner requirement follows the same selection as a scan.
func TestRequirementCheckerFollowsTheSelection(t *testing.T) {
	const off = "scanners:\n  - id: lycaon-sca\n    enabled: false\n"
	const broken = "scanners:\n\t- id: lycaon-sca\n"
	for name, tc := range map[string]struct {
		device, project string
		withheld        bool
		scanner         string
		met             bool
		fault           string
	}{
		"stock":                     {scanner: "lycaon-sca", met: true},
		"undefined":                 {scanner: "definitely-missing-scanner"},
		"off on the device":         {device: off, scanner: "lycaon-sca"},
		"off in the project":        {project: off, scanner: "lycaon-sca"},
		"project file not trusted":  {project: off, withheld: true, scanner: "lycaon-sca", met: true},
		"project file broken":       {project: broken, scanner: "lycaon-sca", fault: scancatalog.ProjectScannersRelPath()},
		"broken file not consulted": {project: broken, withheld: true, scanner: "lycaon-sca", met: true},
	} {
		t.Run(name, func(t *testing.T) {
			home, projectDir := t.TempDir(), t.TempDir()
			for path, body := range map[string]string{scancatalog.UserScannersPath(home): tc.device, scancatalog.ProjectScannersPath(projectDir): tc.project} {
				if body == "" {
					continue
				}
				testutil.FailErr(t, "create settings folder", os.MkdirAll(filepath.Dir(path), 0o755))
				testutil.FailErr(t, "write scanner settings", os.WriteFile(path, []byte(body), 0o600))
			}
			checker := scan.RequirementChecker{ModuleRoot: configlayout.FindModuleRoot(), HomeDir: home,
				ProjectApplies: func(context.Context, string) (bool, error) { return !tc.withheld, nil }}
			reason := checker.UnmetScanner(t.Context(), projectDir, tc.scanner)
			if (reason == "") != tc.met || !strings.Contains(reason, tc.fault) {
				t.Fatalf("reason = %q, want met %t and the fault %q", reason, tc.met, tc.fault)
			}
		})
	}
}
