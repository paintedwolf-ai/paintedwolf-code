//go:build darwin

package fspath_test

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Releases up to 1.0.2 recorded device, number and birth time on macOS.
func TestReleasedRecordStillNamesItsEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entry")
	testutil.FailErr(t, "create", os.WriteFile(path, nil, 0o600))
	now := identities(t, "file", path)[0]
	info, err := os.Lstat(path)
	testutil.FailErr(t, "stat", err)
	number := info.Sys().(*syscall.Stat_t).Ino
	released := func(number uint64) string {
		return "16777232:" + strconv.FormatUint(number, 10) + ":1700000000:12345"
	}
	if !fspath.SameEntryAcrossRestart(released(number), now) || !fspath.SameIncarnation(released(number), now) {
		t.Errorf("the released record of %q was refused", now)
	}
	if fspath.SameEntryAcrossRestart(released(number+1), now) || fspath.SameIncarnation(released(number+1), now) {
		t.Errorf("the released record of another entry matched %q", now)
	}
}
