package hints

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadMergedForRootsKeepsDeviceDefaultWhenProjectOverlayOmitsDefaultHint(t *testing.T) {
	deviceDir := t.TempDir()
	projectDir := t.TempDir()

	deviceYAML := "default_hint: DEVICE_CUSTOM_DEFAULT\nhints:\n  DEVICE_CUSTOM_DEFAULT:\n    message: device fallback\n    severity: warning\n"
	testutil.FailErr(t, "write device overlay", os.WriteFile(UserScanHintsPath(deviceDir), []byte(deviceYAML), 0o600))

	overlayDir := filepath.Join(projectDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(overlayDir, 0o755))
	projectYAML := "rule_hints:\n  custom.rule: DEVICE_CUSTOM_DEFAULT\n"
	testutil.FailErr(t, "write project overlay", os.WriteFile(filepath.Join(overlayDir, "scan-hints.yaml"), []byte(projectYAML), 0o600))

	merged, err := LoadMergedForRoots(deviceDir, []string{projectDir})
	testutil.FailErr(t, "LoadMergedForRoots", err)
	if merged.DefaultHint != "DEVICE_CUSTOM_DEFAULT" {
		t.Fatalf("merged.DefaultHint = %q, want %q", merged.DefaultHint, "DEVICE_CUSTOM_DEFAULT")
	}
	if merged.RuleHints["custom.rule"] != "DEVICE_CUSTOM_DEFAULT" {
		t.Fatalf("merged.RuleHints[custom.rule] = %q, want DEVICE_CUSTOM_DEFAULT", merged.RuleHints["custom.rule"])
	}

	// An explicit default_hint in the project overlay still overrides the device default.
	projectOverrideYAML := "default_hint: PROJECT_OVERRIDE_DEFAULT\n"
	testutil.FailErr(t, "write project override", os.WriteFile(filepath.Join(overlayDir, "scan-hints.yaml"), []byte(projectOverrideYAML), 0o600))
	overridden, err := LoadMergedForRoots(deviceDir, []string{projectDir})
	testutil.FailErr(t, "LoadMergedForRoots override", err)
	if overridden.DefaultHint != "PROJECT_OVERRIDE_DEFAULT" {
		t.Fatalf("overridden.DefaultHint = %q, want %q", overridden.DefaultHint, "PROJECT_OVERRIDE_DEFAULT")
	}
}
