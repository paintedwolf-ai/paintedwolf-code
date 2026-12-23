//go:build darwin || linux

package declindex

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootFileOpenerFIFOReplacementBetweenLstatAndOpen(t *testing.T) {
	modes := []struct {
		name         string
		makeOpener   func(osRoot *os.Root) *rootFileOpener
		expectActive bool
	}{
		{
			name:         "active",
			makeOpener:   newRootFileOpener,
			expectActive: true,
		},
		{
			name: "rootFD=-1",
			makeOpener: func(osRoot *os.Root) *rootFileOpener {
				return &rootFileOpener{osRoot: osRoot, rootFD: -1}
			},
		},
		{
			name: "fallback=true",
			makeOpener: func(osRoot *os.Root) *rootFileOpener {
				o := newRootFileOpener(osRoot)
				o.fallback.Store(true)
				return o
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			rootDir := t.TempDir()
			osRoot, err := os.OpenRoot(rootDir)
			testutil.FailErr(t, "OpenRoot", err)
			defer func() { _ = osRoot.Close() }()

			mgr := NewManager(Host{})
			ext := &testVersionedExtractor{version: "v1"}

			// 1. scanOneFile: regular file passes pre-open Lstat, then is replaced by a
			//    FIFO right before Open. O_NONBLOCK (on both fast path and fallback
			//    osRoot.OpenFile) must prevent blocking and f.Stat() must reject the
			//    non-regular entry with DeclarationStateError.
			scanRel := "fifo_scan.go"
			scanAbs := filepath.Join(rootDir, scanRel)
			testutil.FailErr(t, "write fifo_scan.go", os.WriteFile(scanAbs, []byte("DECL function ScanFIFO\n"), 0o600))

			scanOpener := tc.makeOpener(osRoot)
			defer func() { _ = scanOpener.Close() }()
			if tc.expectActive && scanOpener.rootFD < 0 {
				t.Fatalf("expected active rootFD, got %d", scanOpener.rootFD)
			}
			var scanHookRan bool
			scanOpener.beforeOpen = func(fsPath string) error {
				if fsPath != scanRel {
					return nil
				}
				scanHookRan = true
				testutil.FailErr(t, "remove fifo_scan.go", os.Remove(scanAbs))
				testutil.FailErr(t, "mkfifo fifo_scan.go", unix.Mkfifo(scanAbs, 0o600))
				return nil
			}

			u := scanOneFile(context.Background(), persistedRows{osRoot: osRoot, opener: scanOpener, stampOf: mgr.stampOf, floorOf: mgr.changeFloor, maxBytes: maxDeclarationFileBytes}, DiscoveredFile{Path: scanRel}, ext, 1, 1)
			if !scanHookRan {
				t.Fatal("expected beforeOpen hook to run between Lstat and Open in scanOneFile")
			}
			if u.state != DeclarationStateError {
				t.Fatalf("scanOneFile after FIFO replacement: state = %q, want %q", u.state, DeclarationStateError)
			}
			if tc.expectActive && scanOpener.fallback.Load() {
				t.Fatal("scanOpener unexpectedly fell back to osRoot.OpenFile")
			}

			// 2. recheckFileBeforePublish: regular file passes pre-open Lstat and
			//    os.SameFile, then is replaced by a FIFO right before Open. O_NONBLOCK
			//    must prevent blocking and f.Stat() must reject publication with
			//    symlink_or_nonregular.
			recheckRel := "fifo_recheck.go"
			recheckAbs := filepath.Join(rootDir, recheckRel)
			recheckContent := []byte("DECL function RecheckFIFO\n")
			testutil.FailErr(t, "write fifo_recheck.go", os.WriteFile(recheckAbs, recheckContent, 0o600))
			openedInfo, err := os.Lstat(recheckAbs)
			testutil.FailErr(t, "lstat fifo_recheck.go", err)

			recheckOpener := tc.makeOpener(osRoot)
			defer func() { _ = recheckOpener.Close() }()
			var recheckHookRan bool
			recheckOpener.beforeOpen = func(fsPath string) error {
				if fsPath != recheckRel {
					return nil
				}
				recheckHookRan = true
				testutil.FailErr(t, "remove fifo_recheck.go", os.Remove(recheckAbs))
				testutil.FailErr(t, "mkfifo fifo_recheck.go", unix.Mkfifo(recheckAbs, 0o600))
				return nil
			}

			reason, recErr := recheckFileBeforePublish(osRoot, recheckOpener, fileUpdate{
				path:       recheckRel,
				state:      DeclarationStateComplete,
				openedInfo: openedInfo,
				readBytes:  int64(len(recheckContent)),
			}, mgr.stampOf, maxDeclarationFileBytes)
			if !recheckHookRan {
				t.Fatal("expected beforeOpen hook to run between Lstat and Open in recheckFileBeforePublish")
			}
			if reason != "symlink_or_nonregular" || recErr == nil {
				t.Fatalf("recheckFileBeforePublish after FIFO replacement = (%q, %v), want (symlink_or_nonregular, non-nil)", reason, recErr)
			}
			if tc.expectActive && recheckOpener.fallback.Load() {
				t.Fatal("recheckOpener unexpectedly fell back to osRoot.OpenFile")
			}
		})
	}
}
