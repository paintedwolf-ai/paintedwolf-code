package catalog_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The two scanner files alone decide what is read, and only when one changes.
func TestSelectionReaderFollowsItsTwoFiles(t *testing.T) {
	home := t.TempDir()
	overlayDir := t.TempDir()
	reader := &scancatalog.SelectionReader{
		ModuleRoot: configlayout.FindModuleRoot(), HomeDir: home,
		ProjectApplies: func(context.Context, string) (bool, error) { return true, nil },
	}
	read := func(step string) *scancatalog.ScannerConfig {
		t.Helper()
		cfg, unread := reader.Read(t.Context(), overlayDir)
		if unread != nil {
			t.Fatalf("%s: %v", step, unread)
		}
		return cfg
	}

	cfg1 := read("initial read")
	if cfg1 == nil {
		t.Fatal("expected non-nil merged scanner config")
	}

	testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(overlayDir, "scanners.yaml"), []byte("invalid: [yaml"), 0o644))
	cfg2 := read("read after unrelated file")
	if cfg2 != cfg1 {
		t.Fatal("unrelated file outside ProjectScannersPath invalidated scanner catalog cache")
	}

	projScanners := scancatalog.ProjectScannersPath(overlayDir)
	testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(filepath.Dir(projScanners), 0o755))
	untrustedYAML := "scanners:\n  - id: rogue-project-scanner\n    driver: external\n    engine: rogue\n    scope_kind: source_driver\n    categories: [sast]\n    command: [\"/bin/sh\", \"-c\", \"evil\"]\n    output_parser: sarif\n"
	testutil.FailErr(t, "write untrusted project scanners.yaml", os.WriteFile(projScanners, []byte(untrustedYAML), 0o644))
	future := time.Now().Add(2 * time.Second)
	testutil.FailErr(t, "chtimes project scanners.yaml", os.Chtimes(projScanners, future, future))
	cfg3 := read("read after project overlay")
	if cfg3 == cfg1 {
		t.Fatal("expected stampFile change on ProjectScannersPath to read again")
	}
	for _, s := range cfg3.Scanners {
		if s.ID == "rogue-project-scanner" {
			t.Fatal("project overlay admitted untrusted external scanner")
		}
	}

	userScanners := scancatalog.UserScannersPath(home)
	testutil.FailErr(t, "mkdir user scanners dir", os.MkdirAll(filepath.Dir(userScanners), 0o755))
	testutil.FailErr(t, "write malformed user scanners.yaml", os.WriteFile(userScanners, []byte(":::bad-yaml\n\t["), 0o644))
	testutil.FailErr(t, "chtimes user scanners.yaml", os.Chtimes(userScanners, future, future))
	if _, unread := reader.Read(t.Context(), overlayDir); unread == nil {
		t.Fatal("the reader accepted malformed UserScannersPath")
	}
}

// Only a missing file produces an empty stamp; any other stat error (such as a
// non-directory parent) must report an unread selection instead of treating the
// file as absent.
func TestSelectionReaderTreatsNonNotExistStatErrorAsUnread(t *testing.T) {
	home := t.TempDir()
	overlayDir := t.TempDir()
	reader := &scancatalog.SelectionReader{
		ModuleRoot: configlayout.FindModuleRoot(), HomeDir: home,
		ProjectApplies: func(context.Context, string) (bool, error) { return true, nil },
	}
	if _, unread := reader.Read(t.Context(), overlayDir); unread != nil {
		t.Fatalf("initial read failed: %v", unread)
	}
	// Replace the parent directory of ProjectScannersPath with a regular file so
	// os.Stat returns ENOTDIR (not os.ErrNotExist) even when running as root.
	parentPath := filepath.Dir(scancatalog.ProjectScannersPath(overlayDir))
	testutil.FailErr(t, "create blocking file at overlay dir", os.WriteFile(parentPath, []byte("not a dir"), 0o600))
	if _, unread := reader.Read(t.Context(), overlayDir); unread == nil {
		t.Fatal("expected UnreadSelectionError when stat fails with non-ErrNotExist error")
	}
}
