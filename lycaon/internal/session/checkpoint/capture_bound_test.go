package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCapturePathEnforcesBoundAndIdentityAcrossReplacementRace(t *testing.T) {
	prevMax := captureMaxBytes
	prevOpen := beforeCaptureOpen
	prevRead := beforeCaptureRead
	t.Cleanup(func() {
		captureMaxBytes = prevMax
		beforeCaptureOpen = prevOpen
		beforeCaptureRead = prevRead
	})
	captureMaxBytes = 16

	t.Run("regular file within limit snapshots", func(t *testing.T) {
		beforeCaptureOpen = nil
		beforeCaptureRead = nil
		store, dir := newTestCheckpointStore(t)
		writeProjectFile(t, dir, "ok.txt", "0123456789abcdef")

		entry, skip, err := store.capturePath(t.Context(), "ok.txt")
		testutil.FailErr(t, "capture regular file", err)
		if skip || entry.Op != OpSnapshot || entry.Size != 16 {
			t.Fatalf("capturePath = (%+v, skip=%v), want OpSnapshot size 16", entry, skip)
		}
	})

	t.Run("replaced with oversized file before open is skipped", func(t *testing.T) {
		store, dir := newTestCheckpointStore(t)
		writeProjectFile(t, dir, "race.txt", "small")
		abs := filepath.Join(dir, "race.txt")

		beforeCaptureRead = nil
		beforeCaptureOpen = func() {
			_ = os.Remove(abs)
			_ = os.WriteFile(abs, []byte(strings.Repeat("x", 64)), 0o644)
		}

		entry, skip, err := store.capturePath(t.Context(), "race.txt")
		testutil.FailErr(t, "capture replaced oversized file", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after oversized replacement", entry, skip)
		}
	})

	t.Run("replaced with symlink to outside file before open is skipped", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.txt")
		testutil.FailErr(t, "write outside secret", os.WriteFile(outside, []byte("secret"), 0o600))

		store, dir := newTestCheckpointStore(t)
		writeProjectFile(t, dir, "link.txt", "small")
		abs := filepath.Join(dir, "link.txt")

		beforeCaptureRead = nil
		beforeCaptureOpen = func() {
			_ = os.Remove(abs)
			_ = os.Symlink(outside, abs)
		}

		entry, skip, err := store.capturePath(t.Context(), "link.txt")
		testutil.FailErr(t, "capture symlink swap", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after symlink swap", entry, skip)
		}
	})

	t.Run("grown beyond limit after open before read is bounded and skipped", func(t *testing.T) {
		store, dir := newTestCheckpointStore(t)
		writeProjectFile(t, dir, "grow.txt", "small")
		abs := filepath.Join(dir, "grow.txt")

		beforeCaptureOpen = nil
		beforeCaptureRead = func() {
			f, openErr := os.OpenFile(abs, os.O_WRONLY|os.O_APPEND, 0o644)
			if openErr == nil {
				_, _ = f.WriteString(strings.Repeat("y", 64))
				_ = f.Close()
			}
		}

		entry, skip, err := store.capturePath(t.Context(), "grow.txt")
		testutil.FailErr(t, "capture grown file", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after in-place growth past bound", entry, skip)
		}
	})
}
