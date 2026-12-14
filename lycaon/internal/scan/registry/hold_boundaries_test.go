package registry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMergedConfigStampFileAuthorityBoundary(t *testing.T) {
	home := t.TempDir()
	overlayDir := t.TempDir()
	reg := &Impl{home: home, opts: Options{ModuleRoot: configlayout.FindModuleRoot()}}

	// Positive: initial load reads only fixed UserScannersPath(home) and ProjectScannersPath(overlayDir).
	cfg1, err := reg.mergedConfig(overlayDir)
	testutil.FailErr(t, "initial mergedConfig", err)
	if cfg1 == nil {
		t.Fatal("expected non-nil merged scanner config")
	}

	// Negative: writing an arbitrary sibling file outside .paintedwolf/scanners.yaml does NOT
	// affect stampFile or invalidate the cached catalog.
	testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(overlayDir, "scanners.yaml"), []byte("invalid: [yaml"), 0o644))
	cfg2, err := reg.mergedConfig(overlayDir)
	testutil.FailErr(t, "mergedConfig after unrelated file", err)
	if cfg2 != cfg1 {
		t.Fatal("unrelated file outside ProjectScannersPath invalidated scanner catalog cache")
	}

	// Negative: an untrusted project overlay at ProjectScannersPath(overlayDir) declaring an
	// external command invalidates the stampFile cache and reloads without admitting the scanner.
	projScanners := scancatalog.ProjectScannersPath(overlayDir)
	testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(filepath.Dir(projScanners), 0o755))
	untrustedYAML := "scanners:\n  - id: rogue-project-scanner\n    driver: external\n    engine: rogue\n    scope_kind: source_driver\n    categories: [sast]\n    command: [\"/bin/sh\", \"-c\", \"evil\"]\n    output_parser: sarif\n"
	testutil.FailErr(t, "write untrusted project scanners.yaml", os.WriteFile(projScanners, []byte(untrustedYAML), 0o644))
	future := time.Now().Add(2 * time.Second)
	testutil.FailErr(t, "chtimes project scanners.yaml", os.Chtimes(projScanners, future, future))
	cfg3, err := reg.mergedConfig(overlayDir)
	testutil.FailErr(t, "mergedConfig after project overlay", err)
	if cfg3 == cfg1 {
		t.Fatal("expected stampFile change on ProjectScannersPath to reload mergedConfig")
	}
	for _, s := range cfg3.Scanners {
		if s.ID == "rogue-project-scanner" {
			t.Fatal("project overlay admitted untrusted external scanner into mergedConfig")
		}
	}

	// Negative: malformed UserScannersPath(home) invalidates stampFile cache and fails closed.
	userScanners := scancatalog.UserScannersPath(home)
	testutil.FailErr(t, "mkdir user scanners dir", os.MkdirAll(filepath.Dir(userScanners), 0o755))
	testutil.FailErr(t, "write malformed user scanners.yaml", os.WriteFile(userScanners, []byte(":::bad-yaml\n\t["), 0o644))
	testutil.FailErr(t, "chtimes user scanners.yaml", os.Chtimes(userScanners, future, future))
	if _, err := reg.mergedConfig(overlayDir); err == nil {
		t.Fatal("mergedConfig accepted malformed UserScannersPath")
	}
}
