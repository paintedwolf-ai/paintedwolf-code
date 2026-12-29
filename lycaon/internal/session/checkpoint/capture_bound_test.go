package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCapturePathEnforcesCheckedSizeAndIdentityAcrossRaces(t *testing.T) {
	t.Parallel()

	t.Run("regular file within limit snapshots", func(t *testing.T) {
		t.Parallel()
		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 64
		writeProjectFile(t, dir, "ok.txt", "0123456789abcdef")

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "ok.txt")
		testutil.FailErr(t, "capture regular file", err)
		if skip || entry.Op != OpSnapshot || entry.Size != 16 {
			t.Fatalf("capturePath = (%+v, skip=%v), want OpSnapshot size 16", entry, skip)
		}
	})

	t.Run("within-cap growth between stat and read is skipped", func(t *testing.T) {
		t.Parallel()
		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 64
		writeProjectFile(t, dir, "grow-within-cap.txt", "12345")
		abs := filepath.Join(dir, "grow-within-cap.txt")

		store.beforeCaptureRead = func() {
			f, openErr := os.OpenFile(abs, os.O_WRONLY|os.O_APPEND, 0o644)
			if openErr == nil {
				_, _ = f.WriteString("67890")
				_ = f.Close()
			}
		}

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "grow-within-cap.txt")
		testutil.FailErr(t, "capture within-cap grown file", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip when file grows from 5 to 10 bytes", entry, skip)
		}
	})

	t.Run("within-cap shrinkage between stat and read is skipped", func(t *testing.T) {
		t.Parallel()
		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 64
		writeProjectFile(t, dir, "shrink.txt", "0123456789")
		abs := filepath.Join(dir, "shrink.txt")

		store.beforeCaptureRead = func() {
			_ = os.Truncate(abs, 3)
		}

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "shrink.txt")
		testutil.FailErr(t, "capture truncated file", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip when file shrinks from 10 to 3 bytes", entry, skip)
		}
	})

	t.Run("replaced with different inode before open is skipped", func(t *testing.T) {
		t.Parallel()
		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 64
		writeProjectFile(t, dir, "replace.txt", "12345")
		abs := filepath.Join(dir, "replace.txt")

		store.beforeCaptureOpen = func() {
			tmp := abs + ".next"
			_ = os.WriteFile(tmp, []byte("abcde"), 0o644)
			_ = os.Rename(tmp, abs)
		}

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "replace.txt")
		testutil.FailErr(t, "capture replaced inode", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after inode replacement", entry, skip)
		}
	})

	t.Run("replaced with oversized file before open is skipped", func(t *testing.T) {
		t.Parallel()
		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 16
		writeProjectFile(t, dir, "race.txt", "small")
		abs := filepath.Join(dir, "race.txt")

		store.beforeCaptureOpen = func() {
			_ = os.Remove(abs)
			_ = os.WriteFile(abs, []byte(strings.Repeat("x", 64)), 0o644)
		}

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "race.txt")
		testutil.FailErr(t, "capture replaced oversized file", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after oversized replacement", entry, skip)
		}
	})

	t.Run("replaced with symlink to outside file before open is skipped", func(t *testing.T) {
		t.Parallel()
		outside := filepath.Join(t.TempDir(), "secret.txt")
		testutil.FailErr(t, "write outside secret", os.WriteFile(outside, []byte("secret"), 0o600))

		store, dir := newTestCheckpointStore(t)
		store.maxCaptureBytes = 64
		writeProjectFile(t, dir, "link.txt", "small")
		abs := filepath.Join(dir, "link.txt")

		store.beforeCaptureOpen = func() {
			_ = os.Remove(abs)
			_ = os.Symlink(outside, abs)
		}

		entry, skip, err := store.capturePathInDir(t.Context(), dir, "link.txt")
		testutil.FailErr(t, "capture symlink swap", err)
		if !skip || entry.Op == OpSnapshot {
			t.Fatalf("capturePath = (%+v, skip=%v), want skip after symlink swap", entry, skip)
		}
	})
}
