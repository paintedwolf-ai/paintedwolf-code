package registry

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type ctxOnlyClosingScanner struct {
	id     string
	closed atomic.Bool
}

func (s *ctxOnlyClosingScanner) ID() string { return s.id }
func (s *ctxOnlyClosingScanner) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySAST}
}
func (s *ctxOnlyClosingScanner) Run(context.Context, scan.ScanRequest) (*scanoutput.Result, error) {
	return nil, nil
}
func (s *ctxOnlyClosingScanner) Close(context.Context) error {
	s.closed.Store(true)
	return nil
}

func TestRetireScannersClosesContextOnlyCloser(t *testing.T) {
	sc := &ctxOnlyClosingScanner{id: "ctx-closer"}
	if err := retireScanners(t.Context(), []scan.CodeScanner{sc}); err != nil {
		t.Fatalf("retireScanners: %v", err)
	}
	if !sc.closed.Load() {
		t.Fatal("expected context-only Close(ctx) adapter to be closed on retirement")
	}
}

func TestDeviceSelectionFollowsContentsDespiteUnchangedSizeAndTime(t *testing.T) {
	home := t.TempDir()
	userFile := scancatalog.UserScannersPath(home)
	testutil.FailErr(t, "mkdir user config", os.MkdirAll(filepath.Dir(userFile), 0o700))

	// Two distinct valid YAML files of identical byte length and preserved mtime.
	contentA := "scanners:\n  - id: lycaon-sast\n    enabled: true \n"
	contentB := "scanners:\n  - id: lycaon-sast\n    enabled: false\n"
	if len(contentA) != len(contentB) {
		t.Fatalf("fixture lengths must match: %d vs %d", len(contentA), len(contentB))
	}
	stamp := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "write initial user scanners", os.WriteFile(userFile, []byte(contentA), 0o600))
	testutil.FailErr(t, "pin mtime A", os.Chtimes(userFile, stamp, stamp))

	reg, err := New(t.Context(), Options{ModuleRoot: configlayout.FindModuleRoot(), HomeDir: home})
	testutil.FailErr(t, "new registry", err)
	t.Cleanup(func() { testutil.FailErr(t, "close registry", reg.Close(context.WithoutCancel(t.Context()))) })

	first, unread := reg.selection.Read(t.Context(), "")
	if unread != nil {
		t.Fatalf("first selection read failed: %v", unread)
	}
	if !scannerEnabledInConfig(first, "lycaon-sast") {
		t.Fatal("expected lycaon-sast enabled in initial merged config")
	}

	before := scancatalog.SelectionStamp(home, nil)
	testutil.FailErr(t, "write updated user scanners", os.WriteFile(userFile, []byte(contentB), 0o600))
	testutil.FailErr(t, "pin mtime B", os.Chtimes(userFile, stamp, stamp))
	if before == scancatalog.SelectionStamp(home, nil) {
		t.Fatal("extension selection still describes the old settings")
	}

	second, unread := reg.selection.Read(t.Context(), "")
	if unread != nil {
		t.Fatalf("second selection read failed: %v", unread)
	}
	if scannerEnabledInConfig(second, "lycaon-sast") {
		t.Fatal("selection reader returned stale cached copy after a same-size edit")
	}
}

func scannerEnabledInConfig(cfg *scancatalog.ScannerConfig, id string) bool {
	if cfg == nil {
		return false
	}
	for _, entry := range cfg.Scanners {
		if entry.ID == id {
			return entry.EnabledOrDefault()
		}
	}
	return false
}
