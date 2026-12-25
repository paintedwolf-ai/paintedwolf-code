//go:build !windows

package gittest

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// RequireOrdinaryFile fails when read still answers with something else in
// place of the file: a pipe that offers the file's own content, a device, or a
// file longer than limit. A limit of zero leaves out the long file. read
// returns "" for no answer.
func RequireOrdinaryFile(t *testing.T, path string, limit int64, read func() string) {
	t.Helper()
	content, err := os.ReadFile(path)
	testutil.FailErr(t, "read the ordinary file", err)
	if read() == "" {
		t.Fatalf("%s gives no answer as an ordinary file", path)
	}
	aside := filepath.Join(t.TempDir(), "original")
	testutil.FailErr(t, "set the file aside", os.Rename(path, aside))
	defer func() {
		testutil.FailErr(t, "remove the replacement", os.Remove(path))
		testutil.FailErr(t, "bring the file back", os.Rename(aside, path))
	}()

	stop := offerThroughPipe(t, path, content)
	got := read()
	stop()
	if got != "" {
		t.Errorf("a pipe in place of %s was read: %q", path, got)
	}

	testutil.FailErr(t, "remove the pipe", os.Remove(path))
	testutil.FailErr(t, "link a device", os.Symlink(os.DevNull, path))
	if got := read(); got != "" {
		t.Errorf("a device in place of %s was read: %q", path, got)
	}
	if limit == 0 {
		return
	}
	testutil.FailErr(t, "remove the device link", os.Remove(path))
	// #nosec G703 -- test fixture path created by the caller's test.
	testutil.FailErr(t, "write the long file", os.WriteFile(path, content, 0o600))
	testutil.FailErr(t, "lengthen the file", os.Truncate(path, limit+1))
	if got := read(); got != "" {
		t.Errorf("%s was read although it is longer than %d bytes: %q", path, limit, got)
	}
}

// offerThroughPipe gives every reader of path a pipe of its own that holds
// content and then ends, so a reader that opens pipes answers instead of
// waiting.
func offerThroughPipe(t *testing.T, path string, content []byte) (stop func()) {
	t.Helper()
	testutil.FailErr(t, "create the pipe", syscall.Mkfifo(path, 0o600))
	next := filepath.Join(t.TempDir(), "next")
	var stopped atomic.Bool
	done := make(chan error, 1)
	go func() {
		for !stopped.Load() {
			writer, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				done <- err
				return
			}
			if err := syscall.Mkfifo(next, 0o600); err != nil {
				_ = writer.Close()
				done <- err
				return
			}
			if err := os.Rename(next, path); err != nil {
				_ = writer.Close()
				done <- err
				return
			}
			// A reader that refused the pipe has closed it already.
			_, _ = writer.Write(content)
			_ = writer.Close()
		}
		done <- nil
	}()
	return func() {
		stopped.Store(true)
		release, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		testutil.FailErr(t, "release the writer", err)
		defer func() { _ = release.Close() }()
		testutil.FailErr(t, "offer the pipe", <-done)
	}
}
